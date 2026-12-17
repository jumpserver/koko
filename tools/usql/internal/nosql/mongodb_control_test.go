package nosql

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jumpserver/koko/pkg/commandcontrol"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type mongoPolicy func(commandcontrol.Request) error

func (mongoPolicy) Ready(context.Context, bool) error { return nil }
func (mongoPolicy) Closed() bool                      { return false }
func (p mongoPolicy) Execute(ctx context.Context, r commandcontrol.Request, run func(context.Context) error) error {
	if err := p(r); err != nil {
		return err
	}
	return run(ctx)
}

func TestMongoActualOperationBeforeDriver(t *testing.T) {
	for _, tc := range []struct{ script, op string }{
		{`const cmd = {}; cmd["pi"+"ng"] = 1; try {db.runCommand(cmd)} catch(e){db.runCommand({hello:1})}`, "ping"},
		{`db.getCollection("books").find({rating:5}).toArray()`, "find"},
		{`db.books.bulkWrite([{deleteOne:{filter:{isbn:23}}}])`, "delete"},
		{"show collections", "listCollections"},
		{`db.books.stats()`, "collStats"},
		{`db.books.watch().tryNext()`, "aggregate"},
		{`db.books.bulkWrite([{deleteOne:{filter:{isbn:23}}}],{ordered:false})`, "delete"},
		{`db.getMongo().startSession()`, "startSession"},
	} {
		t.Run(tc.op, func(t *testing.T) {
			s := testMongoRuntime() // no database client: reaching the driver would panic
			var requests int
			s.setCommandControl(mongoPolicy(func(req commandcontrol.Request) error {
				requests++
				if req.Kind != commandcontrol.KindMongoOperation || req.Raw != tc.op || !strings.Contains(req.Command, `"database":"unit"`) || !strings.Contains(req.Command, `"command":{"`+tc.op+`":`) {
					t.Fatalf("unexpected operation: %s", req.Command)
				}
				return commandcontrol.ErrDenied
			}))
			err := s.Execute(t.Context(), io.Discard, tc.script)
			if !errors.Is(err, commandcontrol.ErrDenied) || requests != 1 {
				t.Fatalf("err=%v requests=%d", err, requests)
			}
		})
	}
}

func TestMongoManagedRestrictions(t *testing.T) {
	var blocked int
	s := testMongoRuntime()
	s.setCommandControl(mongoPolicy(func(r commandcontrol.Request) error {
		if r.Kind != commandcontrol.KindMongoOperation || !r.Blocked || r.Command != commandcontrol.BlockedMongoOperation || r.Raw != "" {
			t.Fatal("local rejection did not use the fixed audit marker")
		}
		blocked++
		return commandcontrol.ErrDenied
	}))
	for i, code := range []string{`load("file.js")`, `cat("file.js")`, `new Mongo("local")`, `db.getMongo().getURI()`, `try {db.runCommand({["p"+"wd"]:"hidden"})} catch(e) {db.runCommand({ping:1})}`, `db.runCommand({commitTransaction:1})`, `db.runCommand({find:"x".repeat(70000)})`} {
		if err := s.Execute(t.Context(), io.Discard, code); !errors.Is(err, commandcontrol.ErrDenied) || blocked != i+1 {
			t.Fatalf("code=%q rejected=%d error=%v", code, blocked, err)
		}
	}
	if req, err := mongoSourceRequest(`db.auth("account","secret")`); err == nil || !req.Blocked ||
		req.Raw != "" || req.Command != commandcontrol.LocalRejection(commandcontrol.KindMongoDB).Command {
		t.Fatal("password-bearing source did not produce a local rejection")
	}
	if err := s.operation(t.Context(), "db", bson.D{{Key: "ping", Value: 1}, {Key: "ping", Value: 2}}, nil); !errors.Is(err, commandcontrol.ErrDenied) || blocked != 8 {
		t.Fatal("ambiguous BSON did not produce a rejected audit event")
	}
}

func TestLiveMongoManagedBulkAndCursor(t *testing.T) {
	s, ctx := liveMongoShellAt(t, "USQL_MONGODB_TEST_DSN_FILE")
	var operations []string
	s.setCommandControl(mongoPolicy(func(req commandcontrol.Request) error {
		operations = append(operations, req.Raw)
		if req.Raw == "delete" {
			return commandcontrol.ErrDenied
		}
		return nil
	}))
	runMongoScript(t, s, ctx, `const writes=db.books.bulkWrite([{insertOne:{document:{n:1}}},{insertOne:{document:{n:2}}}],{ordered:false}); assert.eq(2,writes.insertedCount)`)
	err := s.Execute(ctx, io.Discard, `db.books.deleteMany({})`)
	if !errors.Is(err, commandcontrol.ErrDenied) {
		t.Fatalf("delete denial: %v", err)
	}
	runMongoScript(t, s, ctx, `assert.eq(2,db.books.find().batchSize(1).toArray().length)`)
	if got := strings.Join(operations, ","); !strings.HasPrefix(got, "insert,insert,delete,find,getMore") {
		t.Fatalf("operations: %s", got)
	}
}

func TestMongoTransactionInputOwner(t *testing.T) {
	s := testMongoRuntime()
	first, second := new(mongo.Session), new(mongo.Session)
	s.sessions[first] = &mongoSessionState{inTransaction: true}
	s.sessions[second] = &mongoSessionState{inTransaction: true}
	delete(s.sessions, first)
	if !s.keepsInputOwner() {
		t.Fatal("released owner with active transaction")
	}
	s.sessions[second].inTransaction = false
	if s.keepsInputOwner() {
		t.Fatal("retained owner after last transaction")
	}
}

func TestLiveMongoManagedTransactionAndWatch(t *testing.T) {
	s, ctx := liveMongoShell(t)
	var ops []string
	s.setCommandControl(mongoPolicy(func(req commandcontrol.Request) error {
		ops = append(ops, req.Raw)
		return nil
	}))
	runMongoScript(t, s, ctx, `db.createCollection("events"); const tx=db.getMongo().startSession(); tx.startTransaction();`)
	if !s.keepsInputOwner() {
		t.Fatal("released transaction writer")
	}
	runMongoScript(t, s, ctx, `tx.getDatabase(db.getName()).events.insertOne({n:1}); tx.commitTransaction(); tx.endSession();`)
	if s.keepsInputOwner() {
		t.Fatal("retained writer after commit")
	}
	runMongoScript(t, s, ctx, `assert.eq(1,db.events.find().toArray().length); const changes=db.events.watch([], {maxAwaitTimeMS:100}); changes.tryNext();`)
	runMongoScript(t, s, ctx, `db.events.insertOne({n:2}); assert.eq("insert",changes.next().operationType); assert(changes.getResumeToken()); changes.close();`)
	trace := strings.Join(ops, ",")
	for _, pair := range []string{"startSession,startTransaction,insert,commitTransaction,endSession", "aggregate,getMore,insert,getMore,killCursors"} {
		if !strings.Contains(trace, pair) {
			t.Fatalf("unexpected operations %s", trace)
		}
	}
}
