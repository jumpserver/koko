package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jumpserver-dev/sdk-go/model"
	"github.com/jumpserver/koko/pkg/chen/core"
	"github.com/jumpserver/koko/pkg/chen/mongoservice"
)

// A single database command can have multiple ACL inputs. For example, explain
// checks the enclosed operation, but never dispatches a second find.
type mongoCommand struct {
	name, input string
	policies    []string
	audit       core.AuditRecord
	approved    bool
}

type mongoCommands struct {
	provider      core.Provider
	session       *session
	ctx           context.Context
	req           mongoservice.Request
	steps         []*mongoCommand
	current       *mongoCommand
	maskedResults []*mongoCommand
	hideOperands  bool
}

func (p *mongoCommands) add(name, text, title string, policies ...string) {
	if len(policies) == 0 {
		policies = []string{text}
	}
	g := p.session.grant
	safe := g.RedactCredentials(title)
	if safe == title && mongoContainsCredential(g, title) {
		safe = "[command contains a session credential]"
	}
	digest := sha256.Sum256([]byte(text))
	if p.req.Operation == "preview" {
		safe += " (preview)"
	}
	if p.req.Operation == "sample" && name == "find" {
		safe += " (sample)"
	}
	if p.req.Operation == "metadata" && name == "getCollectionInfos" {
		safe += " (metadata)"
	}
	// Keep the durable intent and replay free of operands. Tickets and final
	// audits share the same credential-safe rendering of the actual command.
	req := p.req
	req.Operation = name
	p.steps = append(p.steps, &mongoCommand{
		name: name, input: mongoAuditInput(g, req, text, title), policies: policies,
		audit: core.AuditRecord{
			SQL:            fmt.Sprintf("%s [%x]", safe, digest[:12]),
			RiskClassified: true,
			Replay:         &core.ReplayEvent{Kind: "operation", Title: safe},
		},
	})
}

func (p *mongoCommands) prepare(command, title string) {
	req := p.req
	target := "db.getSiblingDB(" + strconv.Quote(req.Database) + ")"
	coll := target + ".getCollection(" + strconv.Quote(req.Collection) + ")"
	infoSQL := target + ".getCollectionInfos(" + strconv.Quote(req.Collection) + ")"
	switch req.Operation {
	case "find":
		p.add("find", command, title)
		filter := "{}"
		if len(req.Filter) > 0 {
			filter, _ = mongoPolicyValue(req.Filter)
		}
		count := coll + ".countDocuments(" + filter + ")"
		// Preserve the original ACL input. Hint and collation also affect the count.
		var options []string
		if len(req.Hint) > 0 {
			hint, _ := mongoPolicyValue(req.Hint)
			options = append(options, "hint:"+hint)
		}
		if len(req.Collation) > 0 {
			collation, _ := mongoPolicyValue(req.Collation)
			options = append(options, "collation:"+collation)
		}
		if len(options) == 0 {
			p.add("countDocuments", count, coll+".countDocuments")
		} else {
			text := coll + ".countDocuments(" + filter + ",{" + strings.Join(options, ",") + "})"
			p.add("countDocuments", text, coll+".countDocuments", count, text)
		}
	case "sample":
		size := req.PageSize
		if size == 0 {
			size = 20
		}
		find := coll + ".find({})"
		p.add("find", "(sample) "+find+".limit("+strconv.Itoa(size)+")", coll+".find", command, find)
	case "metadata":
		p.add("getCollectionInfos", infoSQL, infoSQL, command, infoSQL)
		p.add("countDocuments", coll+".countDocuments({})", coll+".countDocuments")
		p.add("getIndexes", coll+".getIndexes()", coll+".getIndexes")
		p.add("connectionStatus", "db.adminCommand({connectionStatus:1,showPrivileges:true})", "db.adminCommand.connectionStatus")
	case "explain":
		method := ".find"
		if len(req.Pipeline) > 0 {
			method = ".aggregate"
		}
		p.add("explain", command, title, command, coll+method+strings.TrimPrefix(command, title))
	default:
		p.add(req.Operation, command, title)
	}
	if p.session.grant.HasDataMasking() && (req.Operation == "find" || req.Operation == "sample") {
		p.add("getCollectionInfos", infoSQL, infoSQL)
	}
	p.current = p.steps[0]
}

func (cmd *mongoCommand) classify(d core.AuthorizationDecision, failed bool) {
	if failed || d.ACLID != "" && d.RiskLevel >= cmd.audit.RiskLevel {
		cmd.audit.RiskLevel, cmd.audit.ACLID, cmd.audit.GroupID = d.RiskLevel, d.ACLID, d.GroupID
	}
}

// Core stores at most 4090 characters in apply_run_command. Mark omissions
// explicitly and keep both ends of a long statement, including trailing options.
func (cmd *mongoCommand) reviewInput() string {
	const limit = 4090
	if utf8.RuneCountInString(cmd.input) <= limit {
		return cmd.input
	}
	const omitted = " ... [truncated] ... "
	text := []rune(cmd.input)
	const head = (limit - len(omitted)) / 2
	const tail = limit - len(omitted) - head
	return string(text[:head]) + omitted + string(text[len(text)-tail:])
}

// Resolve every filter before opening tickets. In particular a later denial
// or warning must not cause an already approved ticket to be submitted again.
func (p *mongoCommands) authorize(approval mongoAuthorization, maskErr error) error {
	type review struct {
		cmd     *mongoCommand
		request core.AuthorizationRequest
	}
	var pending []review
	for _, cmd := range p.steps {
		seen := map[[2]string]bool{}
		display := cmd.audit.SQL
		if maskErr == nil {
			display = cmd.reviewInput()
		}
		for _, sql := range cmd.policies {
			request := core.AuthorizationRequest{
				SQL: sql, BatchSQL: display, ReviewSQL: display,
				ConfirmWarnings: approval.ConfirmWarnings,
			}
			decision, err := p.provider.AuthorizeCommand(p.ctx, p.session.grant, request)
			// A masking restriction suppresses prompts, but explicit ACL denials
			// still take precedence. Retain the first match for the denial audit.
			if maskErr != nil && (err == nil || mongoPrompt(err)) {
				if p.current.audit.ACLID == "" && decision.ACLID != "" {
					// Only a matched review rule can be locally rejected in place of
					// a ticket. A masking restriction alone has no ACL to notify.
					if decision.RiskLevel == model.ReviewReject {
						decision.RiskLevel = model.RejectLevel
					}
					cmd.classify(decision, true)
					p.current = cmd
				}
				continue
			}
			var policy *core.PolicyError
			if errors.As(err, &policy) && policy.Code == "command_review_required" {
				key := [2]string{policy.ACLID, policy.GroupID}
				if !seen[key] || policy.ACLID == "" {
					pending = append(pending, review{cmd, request})
				}
				seen[key] = true
				continue
			}
			cmd.classify(decision, err != nil)
			if err != nil {
				p.current = cmd
				return err
			}
		}
	}
	if maskErr != nil {
		return maskErr
	}
	if len(pending) > 0 && !approval.SubmitReview {
		return &core.PolicyError{Code: "command_review_required"}
	}
	for _, r := range pending {
		r.request.SubmitReview = true
		decision, err := p.provider.AuthorizeCommand(p.ctx, p.session.grant, r.request)
		r.cmd.classify(decision, err != nil)
		if err != nil {
			p.current = r.cmd
			return err
		}
		r.cmd.approved = true
	}
	return nil
}

func (p *mongoCommands) persist(record core.AuditRecord) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), 3*time.Second)
	defer cancel()
	if err := p.provider.Record(ctx, p.session.grant, record); err != nil {
		return errors.Join(core.ErrAuditDisk, err)
	}
	return nil
}

func (cmd *mongoCommand) identify() error {
	id, err := uuid.NewRandom()
	if err != nil {
		return errors.Join(core.ErrAuditDisk, err)
	}
	cmd.audit.ID, cmd.audit.CommandID, cmd.audit.StartedAt = "mongo_"+id.String(), id, time.Now()
	return nil
}

func (p *mongoCommands) BeginCommand(ctx context.Context, name string) error {
	for _, cmd := range p.steps {
		if cmd.name != name || !cmd.audit.StartedAt.IsZero() {
			continue
		}
		p.current = cmd
		if err := cmd.identify(); err != nil {
			return err
		}
		intent := cmd.audit
		intent.Output = "outcome unknown"
		intent.Replay = &core.ReplayEvent{Suppress: true}
		if err := p.persist(intent); err != nil {
			return err
		}
		if err := core.StartReplay(p.provider, p.session.grant, &cmd.audit); err != nil {
			return errors.Join(core.ErrAuditDisk, err)
		}
		return p.session.mongoAccess(ctx)
	}
	return core.ErrAuditDisk
}

func (p *mongoCommands) EndCommand(name, output string, failure error) error {
	cmd := p.current
	if cmd == nil || cmd.name != name {
		return core.ErrAuditDisk
	}
	p.current = nil
	code := ""
	if failure != nil {
		_, api := mongoFailure(p.session.grant, failure, p.session.grant.HasDataMasking())
		code = api.Code
	}
	// Do not publish a masked read's operands before the result itself
	// passes the workspace masking checks. Its durable intent is still held.
	if p.session.grant.HasDataMasking() && (name == "find" || name == "countDocuments") {
		cmd.audit.Output, cmd.audit.Error = output, code
		p.maskedResults = append(p.maskedResults, cmd)
		return nil
	}
	return p.finish(cmd, output, code, false)
}

func (p *mongoCommands) finish(cmd *mongoCommand, output, code string, notExecuted bool) error {
	audit := &cmd.audit
	if audit.StartedAt.IsZero() {
		if err := cmd.identify(); err != nil {
			return err
		}
	}
	if code != "" {
		audit.Output = ""
		audit.Replay.Failure, audit.Error = code, code
		if notExecuted {
			audit.Error = "not executed: " + code
		}
	} else {
		audit.Output, audit.Replay.Detail = output, output
		if cmd.approved {
			audit.Replay.Detail = "Review approved · " + output
		}
	}
	g := p.session.grant
	blocked := p.hideOperands || notExecuted || code == "forbidden"
	if !g.HasDataMasking() || !blocked {
		audit.SQL = cmd.input
	}
	audit.FinishedAt = time.Now()
	return p.persist(*audit)
}

// Approved steps may be skipped after a rejection, early failure, or when
// inspecting a read-only view. Never report those steps as executed.
func (p *mongoCommands) finalize(output, code string, notExecuted bool) error {
	var err error
	p.hideOperands = code == "masking_restricted" || code == "forbidden"
	for _, cmd := range p.maskedResults {
		if code == "masking_restricted" && cmd.name == "find" {
			cmd.audit.Error = code
		}
		err = errors.Join(err, p.finish(cmd, cmd.audit.Output, cmd.audit.Error, false))
	}
	// The physical collection check can fail before find starts.
	if p.current == nil && code != "" && p.steps[0].audit.StartedAt.IsZero() {
		p.current = p.steps[0]
		notExecuted = true
	}
	if p.current != nil {
		err = errors.Join(err, p.finish(p.current, output, code, notExecuted))
	}
	for _, cmd := range p.steps {
		if cmd.approved && cmd.audit.FinishedAt.IsZero() {
			err = errors.Join(err, p.finish(cmd, "", "skipped", true))
		}
	}
	return err
}
