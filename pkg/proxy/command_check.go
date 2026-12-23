package proxy

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/jumpserver/koko/pkg/i18n"
	"github.com/jumpserver/koko/pkg/utils"
	"github.com/jumpserver/koko/sdk-go/model"
)

const (
	StatusQuery = "query"
	StatusStart = "start"
	StatusNone  = "none"
)

type commandConfirmStatus struct {
	Status string
	data   string
	Rule   CommandRule
	Cmd    string
	sync.Mutex
	wg sync.WaitGroup

	ctx        context.Context
	cancelFunc context.CancelFunc

	action    model.CommandAction
	Processor string
}

func (c *commandConfirmStatus) SetStatus(status string) {
	c.Lock()
	defer c.Unlock()
	c.Status = status
}

func (c *commandConfirmStatus) SetAction(action model.CommandAction) {
	c.Lock()
	defer c.Unlock()
	c.action = action
}

func (c *commandConfirmStatus) GetAction() model.CommandAction {
	c.Lock()
	defer c.Unlock()
	return c.action
}

func (c *commandConfirmStatus) SetProcessor(processor string) {
	c.Lock()
	defer c.Unlock()
	c.Processor = processor
}

func (c *commandConfirmStatus) GetProcessor() string {
	c.Lock()
	defer c.Unlock()
	return c.Processor
}

func (c *commandConfirmStatus) SetRule(rule CommandRule) {
	c.Lock()
	defer c.Unlock()
	c.Rule = rule
}

func (c *commandConfirmStatus) SetData(data string) {
	c.Lock()
	defer c.Unlock()
	c.data = data
}

func (c *commandConfirmStatus) SetCmd(cmd string) {
	c.Lock()
	defer c.Unlock()
	c.Cmd = cmd
}

func (c *commandConfirmStatus) ResetCtx() {
	c.Lock()
	defer c.Unlock()
	c.ctx, c.cancelFunc = context.WithCancel(context.Background())
}

func (c *commandConfirmStatus) InRunning() bool {
	c.Lock()
	defer c.Unlock()
	switch c.Status {
	case StatusStart:
		return true
	}
	return false
}

func (c *commandConfirmStatus) InQuery() bool {
	c.Lock()
	defer c.Unlock()
	switch c.Status {
	case StatusQuery:
		return true
	}
	return false
}

func (c *commandConfirmStatus) IsNeedCancel(b []byte) bool {
	if len(b) > 0 {
		switch b[0] {
		case CtrlC, CtrlD:
			c.cancelFunc()
			c.wg.Wait()
			return true
		}
	}
	return false
}

const (
	CtrlC = 3
	CtrlD = 4
)

func stripNewLine(cmd string) string {
	cmd = strings.ReplaceAll(cmd, "\r", "")
	cmd = strings.ReplaceAll(cmd, "\n", "")
	return cmd
}

func commandForbiddenMessage(lang i18n.LanguageCode, command string) string {
	return fmt.Sprintf(lang.T("Command `%s` is forbidden"), command)
}

func commandWarningPrompt(lang i18n.LanguageCode) string {
	return lang.T("The command you executed is risky and an alert notification will be sent to the administrator. Do you want to continue?[Y/N]")
}

func commandReviewPrompt(lang i18n.LanguageCode, command string) string {
	return fmt.Sprintf(lang.T("The command '%s' requires review. Continue or not [Y/n]?"), command)
}

func commandReviewWaiting(lang i18n.LanguageCode, command, reviewers, detailURL string) string {
	lines := []string{
		lang.T("Need ticket confirm to execute command, already send email to the reviewers"),
		fmt.Sprintf(lang.T("Ticket Reviewers: %s"), reviewers),
		fmt.Sprintf(lang.T("Could copy website URL to notify reviewers: %s"), detailURL),
		fmt.Sprintf(lang.T("Please waiting for the reviewers to confirm command `%s`, cancel by CTRL+C or CTRL+D."), command),
	}
	return utils.WrapperString(utils.CharNewLine+strings.Join(lines, utils.CharNewLine)+utils.CharNewLine, utils.Green)
}

func commandReviewResult(lang i18n.LanguageCode, processor string, approved bool) string {
	if approved {
		return utils.WrapperString(fmt.Sprintf(lang.T("%s approved"), processor), utils.Green)
	}
	return utils.WrapperString(fmt.Sprintf(lang.T("%s rejected"), processor), utils.Red)
}
