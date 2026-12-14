package session

import (
	"path"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jumpserver-dev/sdk-go/model"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

type CommandMatch struct {
	ACL  *model.CommandACL
	Item *model.CommandFilterItem
	Text string
}

// OrderedCommandACLs returns a session-owned copy in SDK decision order.
func OrderedCommandACLs(source []model.CommandACL) model.CommandACLs {
	result := model.CommandACLs(slices.Clone(source))
	for i := range result {
		result[i].CommandGroups = slices.Clone(result[i].CommandGroups)
	}
	sort.Stable(result)
	return result
}

// SSHExecCommandACLs excludes interactive warnings before the first-match check.
func SSHExecCommandACLs(source []model.CommandACL) model.CommandACLs {
	return slices.DeleteFunc(OrderedCommandACLs(source), func(acl model.CommandACL) bool {
		return acl.Action != model.ActionAccept && acl.Action != model.ActionReject && acl.Action != model.ActionReview
	})
}

// UsesShellACL uses Core's platform classification; SSH also carries device CLIs.
func UsesShellACL(protocol string, platform *model.Platform) bool {
	if protocol != model.ProtocolSSH || platform == nil || platform.Category.Value != "host" {
		return false
	}
	switch platform.Type.Value {
	case "linux", "unix", "macos":
		return true
	}
	return false
}

// MatchCommandACL expects rules in SDK priority order. Each simple command gets
// its own first match; the strongest resulting action governs the submission.
func MatchCommandACL(rules model.CommandACLs, command string, shell bool) CommandMatch {
	return matchCommandACL(rules, command, command, shell)
}

// MatchTerminalCommandACL also recognizes CR-separated terminal paste, while
// keeping the original bytes as the input to user-defined regex rules.
func MatchTerminalCommandACL(rules model.CommandACLs, command string, shell bool) CommandMatch {
	source := command
	if shell && len(rules) > 0 && len(command) <= maxShellInput {
		source = strings.ReplaceAll(strings.ReplaceAll(command, "\r\n", "\n"), "\r", "\n")
	}
	return matchCommandACL(rules, command, source, shell)
}

func matchCommandACL(rules model.CommandACLs, command, source string, shell bool) CommandMatch {
	if len(rules) == 0 {
		return CommandMatch{}
	}
	if shell {
		if calls, ok := parseShellCalls(source); ok {
			return matchShellCalls(rules, command, calls)
		}
	}
	for i := range rules {
		item, action, text := rules[i].Match(command)
		if action != model.ActionUnknown {
			return CommandMatch{&rules[i], &item, text}
		}
	}
	return CommandMatch{}
}

type shellCall struct {
	args   []*syntax.Word
	source string
	// Use the existing text matcher for command positions resolved at runtime.
	opaque string
}

const maxShellInput = 64 << 10

func parseShellCalls(source string) ([]shellCall, bool) {
	var calls []shellCall
	ok := collectShellCalls(source, &calls, 0)
	return calls, ok
}

func collectShellCalls(source string, calls *[]shellCall, depth int) bool {
	const maxCalls = 256
	if depth > 4 || len(source) > maxShellInput || !utf8.ValidString(source) || strings.IndexByte(source, 0) >= 0 {
		return false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(source), "")
	if err != nil {
		return false
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		if len(*calls) > maxCalls {
			return false
		}
		switch n := node.(type) {
		case *syntax.CallExpr:
			for args := n.Args; len(args) > 0 && len(*calls) <= maxCalls; {
				*calls = append(*calls, shellCall{args: args, source: source})
				name := shellLiteral(args[0])
				if name != "" {
					name = path.Base(name)
				}
				if (name == "sh" || name == "bash" || name == "dash") && len(args) >= 3 && args[1].Lit() == "-c" {
					first := len(*calls)
					if script := shellLiteral(args[2]); script != "" && collectShellCalls(script, calls, depth+1) {
						// Positional parameters of the script come from the outer call.
						for i := first; i < len(*calls); i++ {
							if (*calls)[i].opaque != "" {
								(*calls)[i].opaque = source[args[0].Pos().Offset():n.End().Offset()]
							}
						}
						break
					}
				}
				next, opaque := delegatedCommand(name, args[1:])
				if opaque {
					*calls = append(*calls, shellCall{opaque: source[args[0].Pos().Offset():n.End().Offset()]})
				}
				args = next
			}
		case *syntax.DeclClause, *syntax.LetClause, *syntax.TestClause:
			*calls = append(*calls, shellCall{opaque: source[node.Pos().Offset():node.End().Offset()]})
		}
		return true // Also inspect commands nested in substitutions and redirections.
	})
	return len(*calls) <= maxCalls
}

// delegatedCommand recognizes common literal wrapper forms. Other invocation
// conventions keep the text check, including code passed to interpreters.
func delegatedCommand(name string, args []*syntax.Word) ([]*syntax.Word, bool) {
	switch name {
	case "", ".", "eval", "source", "sh", "bash", "dash", "ksh", "zsh", "su", "xargs", "ssh":
		return nil, true
	case "find":
		for _, arg := range args {
			switch shellLiteral(arg) {
			case "", "-exec", "-execdir", "-ok", "-okdir":
				return nil, true
			}
		}
		return nil, false
	case "sudo", "env", "command", "exec", "builtin":
	default:
		return nil, false
	}
	for len(args) > 0 {
		value := shellLiteral(args[0])
		switch {
		case value == "":
			return nil, true
		case value == "--":
			return args[1:], false
		case name == "command" && (value == "-v" || value == "-V"):
			return nil, false
		case name == "sudo" && (value == "-u" || value == "-g" || value == "--user" || value == "--group"):
			if len(args) < 2 {
				return nil, true
			}
			args = args[2:]
		case name == "sudo" && (value == "-n" || value == "-E" || strings.HasPrefix(value, "--user=") || strings.HasPrefix(value, "--group=")),
			name == "env" && value == "-i", name == "command" && value == "-p":
			args = args[1:]
		case strings.HasPrefix(value, "-"):
			return nil, true
		case (name == "env" || name == "sudo") && strings.Contains(value, "="):
			args = args[1:]
		default:
			return args, false
		}
	}
	return nil, false
}

// shellLiteral only removes shell quoting and escapes from a static word.
// Never consult the local environment, expand a glob, or run a substitution.
func shellLiteral(word *syntax.Word) string {
	if lit := word.Lit(); lit != "" && !strings.ContainsAny(lit, "\\~{}*?[!") {
		return lit
	}
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "~{}*?[!") {
				return ""
			}
		case *syntax.SglQuoted:
			if p.Dollar {
				return ""
			}
		case *syntax.DblQuoted:
			if p.Dollar {
				return ""
			}
			for _, quoted := range p.Parts {
				if _, ok := quoted.(*syntax.Lit); !ok {
					return ""
				}
			}
		default:
			return ""
		}
	}
	parts, err := expand.Fields(&expand.Config{}, word)
	if err != nil || len(parts) != 1 {
		return ""
	}
	return parts[0]
}

func matchShellCalls(rules model.CommandACLs, command string, calls []shellCall) CommandMatch {
	// A submission with no executable (such as a comment) can still match a regex.
	if len(calls) == 0 {
		calls = []shellCall{{}}
	}
	decided := make([]bool, len(calls))
	remaining := len(calls)
	var best CommandMatch
	for i := range rules {
		rule := &rules[i]
		for j := range rule.CommandGroups {
			item := rule.CommandGroups[j] // SDK Pattern caches on its receiver.
			var raw string
			var prefixes [][]string
			if item.Type == "command" && item.Content != "" {
				prefixes = commandPrefixes(item.Content)
			}
			if len(prefixes) == 0 {
				raw = matchText(&item, command)
			}
			for k, call := range calls {
				if decided[k] {
					continue
				}
				text := raw
				if len(prefixes) > 0 {
					// An argument in unresolved code cannot grant a command allow.
					if call.opaque != "" && rule.Action == model.ActionAccept {
						continue
					}
					text = call.match(&item, prefixes)
				}
				if text == "" {
					continue
				}
				decided[k] = true
				remaining--
				if best.ACL == nil || stricterAction(rule.Action, best.ACL.Action) {
					best = CommandMatch{rule, &item, text}
				}
				if rule.Action == model.ActionReject || remaining == 0 {
					return best
				}
			}
		}
	}
	return best
}

// At equal priority the SDK orders actions from reject through accept.
func stricterAction(candidate, current model.CommandAction) bool {
	actions := model.CommandACLs{{Action: candidate}, {Action: current}}
	return actions.Less(0, 1)
}

func matchText(item *model.CommandFilterItem, command string) string {
	if p := item.Pattern(); p != nil {
		return p.FindString(command)
	}
	return ""
}

// Each line in a command group is a literal invocation prefix. Commands
// containing shell syntax in the rule itself retain Core's pattern semantics.
func commandPrefixes(content string) [][]string {
	var prefixes [][]string
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.ContainsAny(line, "`$;&|<>()") {
			return nil
		}
		words := strings.Fields(line)
		if strings.ContainsAny(line, "\"'\\") {
			words = nil
			for word, err := range syntax.NewParser().WordsSeq(strings.NewReader(line)) {
				if err != nil {
					return nil
				}
				lit := shellLiteral(word)
				if lit == "" {
					return nil
				}
				words = append(words, lit)
			}
		}
		if len(words) == 0 {
			return nil
		}
		prefixes = append(prefixes, words)
	}
	return prefixes
}

func (c shellCall) match(item *model.CommandFilterItem, prefixes [][]string) string {
	if c.opaque != "" {
		return matchText(item, c.opaque)
	}
	for _, prefix := range prefixes {
		if len(c.args) < len(prefix) {
			continue
		}
		for i, want := range prefix {
			got := shellLiteral(c.args[i])
			if i > 0 && got == "" {
				// Core command rules can contain a literal glob argument.
				got = c.args[i].Lit()
			}
			if i == 0 && !strings.Contains(want, "/") && got != "" {
				got = path.Base(got)
			}
			if got != want && (!item.IgnoreCase || !strings.EqualFold(got, want)) {
				break
			}
			if i == len(prefix)-1 {
				return c.source[c.args[0].Pos().Offset():c.args[i].End().Offset()]
			}
		}
	}
	return ""
}
