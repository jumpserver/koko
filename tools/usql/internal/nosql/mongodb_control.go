package nosql

import (
	"context"
	"errors"
	"regexp"

	"github.com/jumpserver/koko/pkg/commandcontrol"
	"go.mongodb.org/mongo-driver/v2/bson"
)

var errMongoManaged = errors.New("operation unavailable in a managed MongoDB session")

func (s *mongoSession) setCommandControl(control commandExecutor) { s.control = control }

func mongoSourceRequest(source string) (commandcontrol.Request, error) {
	if mongoSensitive(source) {
		return commandcontrol.LocalRejection(commandcontrol.KindMongoDB), errMongoManaged
	}
	return commandcontrol.Request{Kind: commandcontrol.KindMongoDB, Command: source}, nil
}

// Recognize credential APIs and fields while allowing ordinary document names
// such as "author". Recheck the evaluated BSON to cover calculated commands.
var mongoCredentialText = regexp.MustCompile(`(?i)mongodb(?:\+srv)?://|\b(?:connect|Mongo)\s*\(|\b(?:auth|authenticate|saslstart|saslcontinue|getnonce|createuser|updateuser|changeuserpassword|copydb|pwd|password|passphrase|private[_-]?key|(?:security|access|refresh)[_-]?token|api[_-]?(?:key|secret)|client[_-]?secret|secret[_-]?access[_-]?key|secret|keymaterial|authorization|credentials)\b`)

func mongoSensitive(text string) bool { return mongoCredentialText.MatchString(text) }

// Reject over-budget input before asking the BSON encoder to build an extended
// JSON document (binary and escaped strings may expand). Never truncate ACL input.
func mongoDocumentFits(value any, budget *int, depth int) bool {
	if depth > 110 || *budget < 0 {
		return false
	}
	*budget -= 1
	switch v := value.(type) {
	case bson.D:
		seen := make(map[string]struct{})
		for _, e := range v {
			if _, ok := seen[e.Key]; ok {
				return false
			}
			seen[e.Key] = struct{}{}
			*budget -= len(e.Key)
			if !mongoDocumentFits(e.Value, budget, depth+1) {
				return false
			}
		}
	case bson.A:
		for _, e := range v {
			if !mongoDocumentFits(e, budget, depth+1) {
				return false
			}
		}
	case string:
		*budget -= len(v)
	case bson.Binary:
		*budget -= len(v.Data)
	case bson.Regex:
		*budget -= len(v.Pattern) + len(v.Options)
	case bson.JavaScript:
		*budget -= len(v)
	case bson.Symbol:
		*budget -= len(v)
	case bson.CodeWithScope:
		*budget -= len(v.Code)
		return mongoDocumentFits(v.Scope, budget, depth+1)
	}
	return *budget >= 0
}

// Execute the final operation, after JavaScript evaluation and option handling.
// The request uses the enclosing program's context and carries no result data.
func (s *mongoSession) operation(ctx context.Context, database string, command bson.D, run func(context.Context) error) error {
	if s.control == nil {
		return run(ctx)
	}
	if s.controlErr != nil {
		return s.controlErr
	}
	if len(command) == 0 {
		return s.rejectOperation(ctx, errMongoManaged)
	}
	doc := bson.D{{Key: "database", Value: database}, {Key: "command", Value: command}}
	budget := commandcontrol.MaxCommandBytes
	if !mongoDocumentFits(doc, &budget, 0) {
		return s.rejectOperation(ctx, errors.New("MongoDB operation exceeds the command control limit"))
	}
	encoded, err := bson.MarshalExtJSON(doc, true, false)
	if err != nil {
		return s.rejectOperation(ctx, errMongoManaged)
	}
	if len(encoded) > commandcontrol.MaxCommandBytes {
		return s.rejectOperation(ctx, errors.New("MongoDB operation exceeds the command control limit"))
	}
	text := string(encoded)
	if mongoSensitive(text) {
		return s.rejectOperation(ctx, errMongoManaged)
	}
	req := commandcontrol.Request{Kind: commandcontrol.KindMongoOperation, Command: text, Raw: commandcontrol.MongoOperationLabel(command[0].Key)}
	err = s.control.Execute(ctx, req, run)
	if err != nil && (s.control.Closed() || errors.Is(err, commandcontrol.ErrDenied) || errors.Is(err, commandcontrol.ErrCommandCanceled) || errors.Is(err, commandcontrol.ErrSessionCanceled)) {
		// A JavaScript catch handler must not resume a denied or canceled
		// program, including when the lazy cursor is printed after RunProgram.
		s.controlErr = err
		s.vm.Interrupt(err)
	}
	return err
}

// A locally blocked API or computed BSON operation must have its own audit
// ID under the source program. Keys, values and encoder errors stay local.
func (s *mongoSession) rejectOperation(ctx context.Context, cause error) error {
	if s.controlErr != nil {
		return s.controlErr
	}
	req := commandcontrol.LocalRejection(commandcontrol.KindMongoOperation)
	err := s.control.Execute(ctx, req, func(context.Context) error { return cause })
	s.controlErr = errors.Join(cause, err)
	s.vm.Interrupt(s.controlErr)
	return s.controlErr
}

// Session and transaction identifiers belong to the driver. Shell session
// handles track transaction state so a different writer cannot finish it.
func (s *mongoSession) checkSessionFields(command bson.D) error {
	if s.control != nil {
		for _, e := range command {
			switch e.Key {
			case "lsid", "txnNumber", "autocommit", "startTransaction", "commitTransaction",
				"abortTransaction", "prepareTransaction", "coordinateCommitTransaction", "$db":
				return errMongoManaged
			}
		}
	}
	return nil
}

func mongoResultCounts(ctx context.Context, operation string, result bson.D) {
	switch operation {
	case "insert", "update", "delete":
		switch n := docGet(result, "n").(type) {
		case int32:
			commandcontrol.RowsAffected(ctx, int64(n))
		case int64:
			commandcontrol.RowsAffected(ctx, n)
		}
	default:
		cursor := asDocument(docGet(result, "cursor"))
		for _, key := range []string{"firstBatch", "nextBatch"} {
			if batch, ok := docGet(cursor, key).(bson.A); ok {
				commandcontrol.RowsReturned(ctx, int64(len(batch)))
				return
			}
		}
	}
}
