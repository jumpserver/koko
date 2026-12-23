package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jumpserver/koko/pkg/commandcontrol"
	"github.com/jumpserver/koko/pkg/session"
	"github.com/jumpserver/koko/pkg/srvconn"
	"github.com/jumpserver/koko/sdk-go/model"
	"github.com/jumpserver/koko/sdk-go/service"
)

func TestNativeSQLACLRepresentations(t *testing.T) {
	s := &Server{commandACLs: model.CommandACLs{
		{ID: "allow", Action: model.ActionAccept, CommandGroups: []model.CommandFilterItem{{RePattern: "^SELECT"}}},
		{ID: "reject", Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{{RePattern: "^restricted;$"}, {RePattern: "^block\rline$"}}},
		{ID: "review", Action: model.ActionReview, CommandGroups: []model.CommandFilterItem{{RePattern: "^reviewed$"}}},
		{ID: "warn", Action: model.ActionNotifyAndWarn, CommandGroups: []model.CommandFilterItem{{RePattern: "^warning$"}}},
	}}
	for _, tc := range []struct {
		command, raw, acl string
		conflict          bool
	}{
		{"SELECT restricted;", "", "allow", false},
		{"SELECT\n  restricted;", "", "reject", false},
		{"SELECT 1", "restricted;", "reject", false},
		{"  block\nline  ", "", "reject", false},
		{"SELECT\nreviewed", "", "review", false},
		{"reviewed\nwarning", "", "review", true},
	} {
		d, err := matchDatabaseACL(s.commandACLs, tc.command, tc.raw)
		if d.ACLID != tc.acl || (err != nil) != tc.conflict {
			t.Errorf("%q (%q): ACL %q, error %v", tc.command, tc.raw, d.ACLID, err)
		}
	}
}

func TestDatabaseACLMatchesTerminalParser(t *testing.T) {
	// Equal priorities exercise SDK action ordering; each rule shares an alternative.
	var rules model.CommandACLs
	for _, action := range []model.CommandAction{model.ActionAccept, model.ActionWarning, model.ActionReview, model.ActionNotifyAndWarn, model.ActionReject} {
		name := string(action)
		rules = append(rules, model.CommandACL{ID: name, Action: action, CommandGroups: []model.CommandFilterItem{{ID: "group-" + name, RePattern: "^(" + name + "|overlap)$", IgnoreCase: true}}})
	}
	s := &Server{commandACLs: session.OrderedCommandACLs(rules)}
	if err := validateDatabaseACLs(s.commandACLs); err != nil {
		t.Fatal(err)
	}
	parser := Parser{cmdFilterACLs: session.OrderedCommandACLs(rules)}
	for _, line := range []string{"ACCEPT", "warning", "notify_and_warn", "review", "reject", "overlap", "no match"} {
		old, match, ok := parser.IsMatchCommandRule(line)
		got, err := matchDatabaseACL(s.commandACLs, "expanded SQL", "  "+line+"\r\n")
		if err != nil || (got.Action != model.ActionUnknown) != ok ||
			(ok && (got.Action != old.Acl.Action || got.ACLID != old.Acl.ID || got.ItemID != old.Item.ID || got.Matched != match)) {
			t.Errorf("%q: native decision %+v, parser match %v %q, err %v", line, got, old, match, err)
		}
	}
}

func testDatabaseController(s *Server) *databaseController {
	c := newDatabaseController(s)
	c.owner = databaseActor{user: CurrentActiveUser{User: s.connOpts.authInfo.User.String(), UserId: s.connOpts.authInfo.User.ID}, terminal: "terminal", primary: true}
	return c
}

func TestNativeSQLConfirmationAndAudit(t *testing.T) {
	var tickets, canceled atomic.Int32
	var ticketState atomic.Value
	rules := model.CommandACLs{
		{ID: "warn", Action: model.ActionNotifyAndWarn, CommandGroups: []model.CommandFilterItem{{RePattern: "protected"}}},
		{ID: "review", Action: model.ActionReview, CommandGroups: []model.CommandFilterItem{{RePattern: "reviewed-secret"}}},
	}
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Let the virtual clock advance between Core requests.
		w.Header().Set("Connection", "close")
		switch r.URL.Path {
		case service.AclCommandReviewURL:
			var ticket map[string]string
			if err := json.NewDecoder(r.Body).Decode(&ticket); err != nil || r.Method != http.MethodPost || len(ticket) != 3 || ticket["session_id"] != "test" || ticket["cmd_filter_acl_id"] != "review" || ticket["run_command"] != "ALTER USER app PASSWORD '[redacted]'" {
				t.Error("unexpected command review payload")
			}
			if ticketState.Load() == "submit-failed" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			tickets.Add(1)
			_, _ = io.WriteString(w, `{"check_ticket_api":{"method":"get","url":"/status"},"close_ticket_api":{"method":"delete","url":"/cancel"}}`)
		case "/status":
			state := model.LabelField(ticketState.Load().(string))
			if state == "timeout" {
				state = model.TicketOpen
			}
			_ = json.NewEncoder(w).Encode(model.TicketState{State: state, Processor: "reviewer"})
		case "/cancel":
			canceled.Add(1)
			if ticketState.Load() == "review-d" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, "{}")
		default:
			t.Errorf("unexpected ticket request: %s", r.URL.Path)
		}
	}))
	defer core.Close()
	const sql = "SELECT\n protected"
	for _, tc := range []struct {
		input, sql, status, acl string
		risk                    int64
		run                     bool
	}{
		{"N", sql, "canceled", "warn", model.WarningLevel, false},
		{"ctrl-c", sql, "canceled", "warn", model.WarningLevel, false},
		{"ctrl-d", sql, "canceled", "warn", model.WarningLevel, false},
		{"no-answer", sql, "canceled", "warn", model.WarningLevel, false},
		{"confirm", sql, "succeeded", "warn", model.WarningLevel, true},
		{"n", "ALTER USER app PASSWORD 'reviewed-secret'", "canceled", "review", model.ReviewCancel, false},
		{"review-d", "ALTER USER app PASSWORD 'reviewed-secret'", "canceled", "review", model.ReviewCancel, false},
		{"review-c", "ALTER USER app PASSWORD 'reviewed-secret'", "canceled", "review", model.ReviewCancel, false},
		{"submit-failed", "ALTER USER app PASSWORD 'reviewed-secret'", "canceled", "review", model.ReviewCancel, false},
		{"closed", "ALTER USER app PASSWORD 'reviewed-secret'", "canceled", "review", model.ReviewCancel, false},
		{"timeout", "ALTER USER app PASSWORD 'reviewed-secret'", "canceled", "review", model.ReviewCancel, false},
		{"approved", "ALTER USER app PASSWORD 'reviewed-secret'", "succeeded", "review", model.ReviewAccept, true},
		{"rejected", "ALTER USER app PASSWORD 'reviewed-secret'", "denied", "review", model.ReviewReject, false},
		{"revoke", sql, "canceled", "warn", model.WarningLevel, false},
	} {
		runCase := func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 16*time.Minute)
			defer cancel()
			api, err := service.NewAuthJMService(service.JMSCoreHost(core.URL))
			if err != nil {
				t.Fatal(err)
			}
			token := &model.ConnectToken{Protocol: srvconn.ProtocolPostgresql, ExpireAt: model.ExpireInfo(time.Now().Add(time.Hour).Unix()), User: model.User{ID: "owner-id", Username: "owner"}}
			s := &Server{
				ID: "test", connOpts: &ConnectionOptions{authInfo: token}, account: &token.Account, jmsService: api,
				backgroundRecorder: &CommandRecorder{queue: make(chan *model.Command, 1)},
				commandACLs:        session.OrderedCommandACLs(rules),
			}
			ticketState.Store(tc.input)
			controller := testDatabaseController(s)
			actor := controller.owner
			const tail = "SELECT pending;\n"
			controller.issued = uint64(len(tail))
			parent, child := net.Pipe()
			done := make(chan struct{})
			go func() { defer close(done); _ = commandcontrol.Serve(ctx, parent, controller) }()
			var retried bool
			onNotice := func(notice databaseNotice) {
				message := string(controller.render(notice))
				if message == "" {
					return
				}
				if strings.Contains(message, "reviewed-secret") {
					t.Error("review prompt disclosed the password")
				}
				if strings.Contains(message, "CTRL+C") {
					controller.filterConfirmation(controller.owner, []byte("n"))
					controller.filterConfirmation(controller.owner, []byte("SELECT pending;\r"))
					switch tc.input {
					case "review-c", "review-d":
						key := byte(CtrlC)
						if tc.input == "review-d" {
							key = CtrlD
						}
						controller.filterConfirmation(controller.owner, []byte{key})
					}
					return
				}
				if notice.prompt == nil {
					want := "reviewer " + tc.input
					switch tc.input {
					case "submit-failed":
						want = "Command review submission failed."
					case "closed":
						want = "The command review was closed."
					case "timeout", "no-answer":
						want = "Command approval timed out."
					}
					if !strings.Contains(message, want) {
						t.Errorf("unexpected review result %q", message)
					}
					return
				}
				input := tc.input
				switch tc.input {
				case "no-answer":
					return
				case "N":
					if !retried {
						retried = true
						controller.filterConfirmation(controller.owner, []byte("Y\r"))
						_, _, _ = controller.reserveInput(controller.owner, []byte("Y"), true)
						return
					}
				case "ctrl-c":
					input = string([]byte{CtrlC})
				case "ctrl-d":
					input = string([]byte{CtrlD})
				case "confirm":
					_, _, _ = controller.reserveInput(controller.owner, []byte{CtrlC, 'Y'}, true)
					input = "y"
				case "revoke", "review-c", "review-d", "approved", "rejected", "submit-failed", "closed", "timeout":
					if tc.input == "revoke" {
						s.permission.Revoke(time.Now())
					}
					input = "Y"
				}
				if consumed, _ := controller.filterConfirmation(controller.owner, []byte(input)); !consumed {
					t.Error("confirmation leaked to child")
				}
			}
			go func() {
				for {
					select {
					case notice := <-controller.notices:
						onNotice(notice)
					case <-ctx.Done():
						return
					case <-done:
						return
					}
				}
			}()
			client, err := commandcontrol.NewClient(ctx, child, func(string) {
				t.Error("approval text was sent to usql")
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = client.Close()
				<-done
			}()
			editor := client.EditorInput(nil, io.NopCloser(strings.NewReader(tail)))
			start := time.Now()
			ran := false
			err = client.Execute(ctx, commandcontrol.Request{Kind: commandcontrol.KindSQL, Command: tc.sql}, func(runCtx context.Context) error {
				commandcontrol.RowsReturned(runCtx, 0)
				ran = true
				return nil
			})
			wantErr := commandcontrol.ErrCommandCanceled
			if tc.input == "revoke" {
				wantErr = commandcontrol.ErrSessionCanceled
			}
			if tc.input == "rejected" {
				wantErr = commandcontrol.ErrDenied
			}
			if ran != tc.run || (tc.run && err != nil) || (!tc.run && !errors.Is(err, wantErr)) {
				t.Fatalf("%q: ran=%t, error=%v", tc.input, ran, err)
			}
			if tc.input == "timeout" && time.Since(start) != 15*time.Minute {
				t.Fatalf("command canceled after %s", time.Since(start))
			}
			select {
			case record := <-s.backgroundRecorder.queue:
				if record.Input != s.CommandDisplay(tc.sql) || record.CmdFilterAclId != tc.acl || record.RiskLevel != tc.risk ||
					record.User != token.User.String() || !strings.HasPrefix(record.Output, "["+tc.status+"]") ||
					(tc.run && !strings.Contains(record.Output, "rows returned: 0")) {
					t.Fatalf("%q: wrong audit: %+v", tc.input, record)
				}
			case <-ctx.Done():
				t.Fatal("missing command audit")
			}
			if errors.Is(err, commandcontrol.ErrCommandCanceled) || errors.Is(err, commandcontrol.ErrDenied) {
				if err := client.Ready(ctx, true); err != nil {
					t.Fatal("editor did not resume", err)
				}
				if _, err := editor.Read(make([]byte, 1)); err != io.EOF {
					t.Fatal("editor retained input from the canceled or rejected command")
				}
			}
			if tc.input == "timeout" {
				const fresh = "SELECT 1"
				if write, _, err := controller.reserveInput(actor, []byte(fresh+";\r"), false); !write || err != nil {
					t.Fatal("editor refused fresh input", err)
				}
				if err := client.Execute(ctx, commandcontrol.Request{Kind: commandcontrol.KindSQL, Command: fresh}, func(context.Context) error { return nil }); err != nil {
					t.Fatal("fresh command failed after review timeout", err)
				}
			}
		}
		t.Run(tc.input, func(t *testing.T) { synctest.Test(t, runCase) })
	}
	if tickets.Load() != 6 || canceled.Load() != 3 {
		t.Fatalf("submitted %d tickets, canceled %d", tickets.Load(), canceled.Load())
	}
}

func TestNativeSQLUnconfirmedResult(t *testing.T) {
	token := &model.ConnectToken{Protocol: srvconn.ProtocolPostgresql, ExpireAt: model.ExpireInfo(time.Now().Add(time.Hour).Unix())}
	token.Account.Secret = "session-password"
	s := &Server{connOpts: &ConnectionOptions{authInfo: token}, account: &token.Account,
		backgroundRecorder: &CommandRecorder{queue: make(chan *model.Command, 1)}}
	c := testDatabaseController(s)
	req := commandcontrol.Request{ID: 1, Kind: commandcontrol.KindSQL, Command: "SELECT 'session-password'"}
	d, err := c.Authorize(context.Background(), req)
	if err != nil || d.Action != commandcontrol.Allow {
		t.Fatalf("authorization: %+v, %v", d, err)
	}
	result := commandcontrol.Result{ID: req.ID, Status: commandcontrol.Unknown}
	if err := c.Report(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	record := <-s.backgroundRecorder.queue
	if strings.Contains(record.Input, token.Account.Secret) || !strings.Contains(record.Output, "unknown") {
		t.Fatalf("wrong unconfirmed audit: %+v", record)
	}
	if c.Report(context.Background(), result) == nil {
		t.Fatal("accepted duplicate result")
	}
	d, err = c.Authorize(context.Background(), commandcontrol.Request{ID: 2, Kind: commandcontrol.KindSQL, Oversized: true})
	if err != nil || d.Action != commandcontrol.Deny || c.pending[2] == nil || c.pending[2].Command == "" {
		t.Fatalf("oversized native authorization: %+v, %v", d, err)
	}
}

func TestNativeSQLSessionGuard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		paused bool
		ttl    time.Duration
	}{
		{"paused", true, time.Hour}, {"expired", false, -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := &model.ConnectToken{Protocol: srvconn.ProtocolPostgresql, ExpireAt: model.ExpireInfo(time.Now().Add(tc.ttl).Unix())}
			s := &Server{connOpts: &ConnectionOptions{authInfo: token}, account: &token.Account}
			s.operationPaused.Store(tc.paused)
			d, err := testDatabaseController(s).Authorize(t.Context(), commandcontrol.Request{ID: 1, Kind: commandcontrol.KindSQL, Command: "SELECT 1"})
			if err != nil || d.Action != commandcontrol.Deny {
				t.Fatalf("unexpected decision %+v, %v", d, err)
			}
		})
	}
}

func TestDatabaseInputOwnership(t *testing.T) {
	c := newDatabaseController(&Server{})
	a := databaseActor{terminal: "a", primary: true}
	b := databaseActor{terminal: "b"}
	if write, _, err := c.reserveInput(a, []byte("one\rtwo\r"), false); !write || err != nil {
		t.Fatal(err)
	}
	for _, boundary := range []struct {
		fresh  bool
		offset uint64
	}{{true, 4}, {false, 8}} {
		if err := c.Ready(t.Context(), boundary.fresh, boundary.offset); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.reserveInput(b, []byte("x"), false); !errors.Is(err, errEditorBusy) {
			t.Fatal("transferred a pending edit")
		}
	}
	if err := c.Ready(t.Context(), true, 8); err != nil {
		t.Fatal(err)
	}
	if write, _, err := c.reserveInput(b, []byte("x"), false); !write || err != nil {
		t.Fatal("second writer never acquired editor")
	}
	if c.Ready(t.Context(), true, 10) == nil {
		t.Fatal("trusted unissued input offset")
	}
}

func TestDatabaseWriterStopsOnInterruptedReservation(t *testing.T) {
	session := &SwitchSession{}
	session.pausedStatus.Store(true)
	requests, failures := startSessionWriter(sessionWriterTestConnection{}, t.Context().Done(), session.filterUserInput)
	requests <- sessionWriteRequest{data: []byte("pending"), reserved: true}
	if err := <-failures; !errors.Is(err, errInterruptedDatabaseWrite) {
		t.Fatal(err)
	}
}

func TestDatabaseNestedAuditAttribution(t *testing.T) {
	token := &model.ConnectToken{Protocol: srvconn.ProtocolMongoDB, ExpireAt: model.ExpireInfo(time.Now().Add(time.Hour).Unix())}
	s := &Server{connOpts: &ConnectionOptions{authInfo: token}, account: &token.Account, backgroundRecorder: &CommandRecorder{queue: make(chan *model.Command, 2)},
		commandACLs: model.CommandACLs{
			{ID: "review", Action: model.ActionReview, CommandGroups: []model.CommandFilterItem{{RePattern: "^find$"}}},
			{ID: "protected", Priority: 1, Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{{ID: "find-group", RePattern: "^find$"}}},
		}}
	c := newDatabaseController(s)
	c.owner = databaseActor{terminal: "member", user: CurrentActiveUser{User: "member"}}
	d, err := c.Authorize(t.Context(), commandcontrol.Request{ID: 1, Kind: commandcontrol.KindMongoDB, Command: "db.items.find()"})
	if err != nil || d.Action != commandcontrol.Allow {
		t.Fatal(d, err)
	}
	d, err = c.Authorize(t.Context(), commandcontrol.Request{ID: 2, ParentID: 1, Kind: commandcontrol.KindMongoOperation, Command: `{"database":"db","command":{"find":"row-value"}}`, Raw: "update"})
	if err != nil || d.Action != commandcontrol.Deny {
		t.Fatal(d, err)
	}
	if err = c.Report(t.Context(), commandcontrol.Result{ID: 2, Status: commandcontrol.Denied}); err != nil {
		t.Fatal(err)
	}
	audit := <-s.backgroundRecorder.queue
	if audit.User != "member" || audit.Input != "[MongoDB find]" || audit.CmdFilterAclId != "protected" || !strings.Contains(audit.Output, "acl_id=protected group_id=find-group") || strings.Contains(audit.Output, "row-value") {
		t.Fatal(audit)
	}
}

func TestMongoOperationACLInputs(t *testing.T) {
	req := commandcontrol.Request{Kind: commandcontrol.KindMongoOperation, Command: `{"database":"admin","command":{"serverStatus":1}}`, Raw: "find"}
	label, inputs := nestedOperationInputs(req)
	if label != "[MongoDB operation]" {
		t.Fatal("unexpected audit label", label)
	}
	for _, pattern := range []string{"^serverStatus$", "^MongoDB command$"} {
		s := Server{commandACLs: model.CommandACLs{{Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{{RePattern: pattern}}}}}
		if rule, err := matchDatabaseACL(s.commandACLs, inputs...); err != nil || rule.Action != model.ActionReject {
			t.Fatalf("rule %q: got %v, %v", pattern, rule.Action, err)
		}
	}
	req.Command = `{"database":"admin","command":{}}`
	_, inputs = nestedOperationInputs(req)
	if _, err := matchDatabaseACL(nil, inputs...); err == nil {
		t.Fatal("accepted MongoDB operation without a name")
	}
}

func TestMongoReviewMatchesSourceOnly(t *testing.T) {
	const source = `db.users.deleteOne({name: "Alice"})`
	token := &model.ConnectToken{Protocol: srvconn.ProtocolMongoDB, ExpireAt: model.ExpireInfo(time.Now().Add(time.Minute).Unix())}
	s := &Server{connOpts: &ConnectionOptions{authInfo: token}, commandACLs: model.CommandACLs{
		{ID: "review", Action: model.ActionReview, CommandGroups: []model.CommandFilterItem{{RePattern: `\bdelete\b`}}},
	}}
	c := testDatabaseController(s)
	req := commandcontrol.Request{ID: 1, Kind: commandcontrol.KindMongoDB, Command: source}
	if d, err := c.Authorize(t.Context(), req); err != nil || d.Action != commandcontrol.Allow {
		t.Fatal(d, err)
	}
	op := commandcontrol.Request{ID: 2, ParentID: 1, Kind: commandcontrol.KindMongoOperation,
		Command: `{"database":"test","command":{"delete":"users","deletes":[{"q":{"name":"Alice"},"limit":1}]}}`}
	if d, err := c.Authorize(t.Context(), op); err != nil || d.Action != commandcontrol.Allow {
		t.Fatal(d, err)
	}
	if item := c.pending[2]; item.CmdFilterACLId != "" || item.Command != "[MongoDB delete]" {
		t.Fatal("operation inherited a review or exposed its arguments")
	}

	s.commandACLs[0].CommandGroups[0].RePattern = `\bdeleteOne\b`
	c = testDatabaseController(s)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		select {
		case notice := <-c.notices:
			if !strings.Contains(string(c.render(notice)), terminalReviewText(source)) {
				t.Error("review prompt did not contain the original command")
			}
			c.filterConfirmation(c.owner, []byte("n"))
		case <-ctx.Done():
		}
	}()
	if d, err := c.Authorize(ctx, req); err != nil || d.Action != commandcontrol.Cancel {
		t.Fatal(d, err)
	}
	if item := c.pending[1]; item.CmdFilterACLId != "review" || item.Command != source {
		t.Fatal("review did not retain the submitted command")
	}
}

func TestGeneratedOperationConfirmationRequiresFullDisplay(t *testing.T) {
	token := &model.ConnectToken{Protocol: srvconn.ProtocolMongoDB, ExpireAt: model.ExpireInfo(time.Now().Add(time.Minute).Unix())}
	s := &Server{connOpts: &ConnectionOptions{authInfo: token}, commandACLs: model.CommandACLs{
		{ID: "warn-find", Action: model.ActionNotifyAndWarn, CommandGroups: []model.CommandFilterItem{{RePattern: "^find$"}}},
	}}
	c := testDatabaseController(s)
	d, err := c.Authorize(t.Context(), commandcontrol.Request{ID: 1, Kind: commandcontrol.KindMongoDB, Command: "db.items.find(filter)"})
	if err != nil || d.Action != commandcontrol.Allow {
		t.Fatal(d, err)
	}
	d, err = c.Authorize(t.Context(), commandcontrol.Request{ID: 2, ParentID: 1, Kind: commandcontrol.KindMongoOperation, Command: `{"database":"db","command":{"find":"items","filter":{"id":"from-prior-query"}}}`})
	if err != nil || d.Action != commandcontrol.Deny || strings.Contains(d.Message, "from-prior-query") {
		t.Fatal(d, err)
	}
}

func TestDatabaseCredentialsAndPolicyFailure(t *testing.T) {
	token := &model.ConnectToken{Protocol: srvconn.ProtocolPostgresql, ExpireAt: model.ExpireInfo(time.Now().Add(time.Minute).Unix())}
	s := &Server{connOpts: &ConnectionOptions{authInfo: token}, account: &token.Account}
	for _, tc := range []struct {
		input      string
		reviewable bool
	}{
		{"CREATE USER app@'%' IDENTIFIED WITH mysql_native_password BY 'new-value'", true},
		{"ALTER LOGIN [app] WITH PASSWORD = N'new-value'", true},
		{"ALTER USER app IDENTIFIED BY \"new-value\"", true},
		{"ALTER USER app /* metadata */ PASSWORD 'new-value'; SELECT 2", false},
		{"CREATE CREDENTIAL c WITH IDENTITY='u', SECRET='new-value'", false},
		{"SELECT * FROM s3('bucket', 'id', 'new-value')", false},
	} {
		got, reviewable := s.databaseDisplayInput(tc.input)
		if strings.Contains(got, "new-value") || reviewable != tc.reviewable {
			t.Errorf("unexpected credential display or review eligibility: %q", got)
		}
	}
	if err := validateDatabaseACLs(nil); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []model.CommandACL{
		{Action: model.ActionReject},
		{ID: "rule", Action: model.ActionUnknown},
		{ID: "rule", Action: model.ActionReject, CommandGroups: []model.CommandFilterItem{{RePattern: "("}}},
	} {
		if validateDatabaseACLs(model.CommandACLs{rule}) == nil {
			t.Fatalf("accepted invalid session rule: %+v", rule)
		}
	}
}

func TestDatabaseAuditRedisSettlement(t *testing.T) {
	token := &model.ConnectToken{Protocol: srvconn.ProtocolRedis, ExpireAt: model.ExpireInfo(time.Now().Add(time.Minute).Unix())}
	s := &Server{connOpts: &ConnectionOptions{authInfo: token}, account: &token.Account, backgroundRecorder: &CommandRecorder{queue: make(chan *model.Command, 2)}}
	c := testDatabaseController(s)
	c.owner.user = CurrentActiveUser{User: "guest", UserId: "guest-id"}
	c.owner.source = model.CommandSourceAI
	req := commandcontrol.Request{ID: 2, Kind: commandcontrol.KindRedis, Command: "INCR counter"}
	if d, err := c.Authorize(t.Context(), req); err != nil || d.Action != commandcontrol.Allow {
		t.Fatal("queue authorization failed")
	}
	if err := c.Report(t.Context(), commandcontrol.Result{ID: req.ID, Status: commandcontrol.Queued}); err != nil {
		t.Fatal(err)
	}
	c.owner = databaseActor{}
	if err := c.Report(t.Context(), commandcontrol.Result{ID: req.ID, Status: commandcontrol.Failed, SettledBy: 3}); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"[queued]", "[failed]"} {
		item := <-s.backgroundRecorder.queue
		if item.User != "guest - AI" || item.Input != req.Command || !strings.HasPrefix(item.Output, status) ||
			!strings.Contains(item.Output, "request_id=2 source=ai actor_id=guest-id") || (status == "[failed]") != strings.Contains(item.Output, "settled_by=3") {
			t.Fatalf("wrong transaction audit: %+v", item)
		}
	}
}
