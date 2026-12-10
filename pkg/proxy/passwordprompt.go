package proxy

import (
	"regexp"
	"strings"
	"sync"

	"github.com/jumpserver/koko/pkg/i18n"
)

// Password prompts printed by sudo, su, PAM and SSSD are translated, so each
// locale lists its own in the "password prompts" entry, one per line. "%s"
// stands for the user name and the whole prompt line has to match.
type localizedPromptSet struct {
	literals map[string]struct{}
	patterns []*regexp.Regexp
}

var (
	localizedPrompts     *localizedPromptSet
	localizedPromptsOnce sync.Once

	promptColons = strings.NewReplacer("：", ":", "︰", ":")
)

// normalizePrompt makes equivalent prompts comparable: it ignores case and
// spacing, and treats the colon variants used by some languages as ":".
func normalizePrompt(s string) string {
	s = strings.Join(strings.Fields(promptColons.Replace(s)), " ")
	return strings.ToLower(strings.ReplaceAll(s, " :", ":"))
}

func newLocalizedPromptSet(templates []string) *localizedPromptSet {
	set := &localizedPromptSet{literals: make(map[string]struct{})}
	for _, tpl := range templates {
		tpl = normalizePrompt(tpl)
		if tpl == "" {
			continue
		}
		if !strings.Contains(tpl, "%s") {
			set.literals[tpl] = struct{}{}
			continue
		}
		pattern := strings.ReplaceAll(regexp.QuoteMeta(tpl), "%s", ".+")
		if re, err := regexp.Compile("^" + pattern + "$"); err == nil {
			set.patterns = append(set.patterns, re)
		}
	}
	return set
}

func (s *localizedPromptSet) match(ps1 string) bool {
	ps1 = normalizePrompt(ps1)
	if _, ok := s.literals[ps1]; ok {
		return true
	}
	for _, re := range s.patterns {
		if re.MatchString(ps1) {
			return true
		}
	}
	return false
}

func isLocalizedPasswordPrompt(ps1 string) bool {
	localizedPromptsOnce.Do(func() {
		var templates []string
		// The prompt language is the one of the target system, not of the user,
		// so the prompts of every language are accepted.
		for _, code := range i18n.AllCodes {
			if list := code.T("password prompts"); list != "password prompts" {
				templates = append(templates, strings.Split(list, "\n")...)
			}
		}
		localizedPrompts = newLocalizedPromptSet(templates)
	})
	return localizedPrompts.match(ps1)
}
