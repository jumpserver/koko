package tunnel

import (
	"context"
	"errors"
	"net"
	"strconv"

	"github.com/jumpserver/koko/pkg/lion/gateway"
	"github.com/jumpserver/koko/pkg/lion/guacd"
	"golang.org/x/crypto/ssh"
)

type JMSGuacamoleError struct {
	code int
	msg  string
}

func (g JMSGuacamoleError) String() string {
	ins := g.Instruction()
	return ins.String()
}

func (g JMSGuacamoleError) Instruction() guacd.Instruction {
	return guacd.NewInstruction(
		guacd.InstructionServerError,
		g.msg,
		strconv.Itoa(g.code))
}

func NewJMSGuacamoleError(code int, msg string) JMSGuacamoleError {
	return JMSGuacamoleError{
		code: code,
		msg:  msg,
	}
}

func connectionError(err error, fallback JMSGuacamoleError) JMSGuacamoleError {
	if errors.Is(err, gateway.ErrSVNCAuth) {
		return NewJMSGuacamoleError(769, "SVNC-2001")
	}
	return fallback
}

// Only SVNC forwards carry a diagnostic identifier. Keep the native status
// for older clients and never send the underlying SSH error to the browser.
func svncConnectionError(err error) JMSGuacamoleError {
	var decision gateway.ConfirmationError
	if errors.As(err, &decision) {
		return NewJMSGuacamoleError(520, string(decision))
	}
	var rejected *ssh.OpenChannelError
	var network *net.OpError
	errors.As(err, &network)
	switch {
	case errors.Is(err, gateway.ErrSVNCGateway):
		return NewJMSGuacamoleError(1007, "SVNC-1003")
	case errors.Is(err, gateway.ErrSVNCHostKey):
		return NewJMSGuacamoleError(769, "SVNC-2002")
	case errors.Is(err, gateway.ErrSVNCRFBAuth):
		return NewJMSGuacamoleError(769, "SVNC-3003")
	case errors.Is(err, gateway.ErrSVNCAuth):
		return connectionError(err, ErrAPIFailed)
	case errors.Is(err, context.DeadlineExceeded), network != nil && network.Timeout():
		return NewJMSGuacamoleError(514, "SVNC-1002")
	case errors.Is(err, gateway.ErrSVNCHandshake):
		return NewJMSGuacamoleError(515, "SVNC-1004")
	case errors.Is(err, gateway.ErrSVNCLogin):
		return NewJMSGuacamoleError(520, "SVNC-3002")
	case errors.Is(err, gateway.ErrSVNCDesktop):
		return NewJMSGuacamoleError(520, "SVNC-3001")
	case network != nil && network.Op == "dial", errors.As(err, &rejected):
		return NewJMSGuacamoleError(519, "SVNC-1001")
	default:
		return NewJMSGuacamoleError(515, "SVNC-0000")
	}
}

func guacdErrorInstruction(err error) guacd.Instruction {
	var protocolErr *guacd.ProtocolError
	if errors.As(err, &protocolErr) {
		return protocolErr.Instruction
	}
	return ErrGuacamoleServer.Instruction()
}

const (
	InstructionJmsEvent = "jms_event"
)

func NewJmsEventInstruction(event string, jsonData string) guacd.Instruction {
	return guacd.NewInstruction(InstructionJmsEvent, event, jsonData)
}

// todo: 构造一种通用的错误框架，方便前后端处理异常

func NewJMSIdleTimeOutError(min int) JMSGuacamoleError {
	return NewJMSGuacamoleError(1003, strconv.Itoa(min))
}

func NewJMSMaxSessionTimeError(hour int) JMSGuacamoleError {
	return NewJMSGuacamoleError(1010, strconv.Itoa(hour))
}

var (
	ErrNoSession = NewJMSGuacamoleError(1000, "Not Found Session")

	ErrAuthUser = NewJMSGuacamoleError(1001, "Not auth user")

	ErrBadParams = NewJMSGuacamoleError(1002, "Not session params")

	//ErrIdleTimeOut = NewJMSGuacamoleError(1003, "Terminated by idle timeout")

	ErrPermissionExpired = NewJMSGuacamoleError(1004, "Terminated by permission expired")

	//ErrTerminatedByAdmin = NewJMSGuacamoleError(1005, "Terminated by Admin")

	ErrAPIFailed = NewJMSGuacamoleError(1006, "API failed")

	ErrGatewayFailed = NewJMSGuacamoleError(1007, "Gateway not available")

	ErrGuacamoleServer = NewJMSGuacamoleError(1008, "Connect guacamole server failed")

	ErrPermission = NewJMSGuacamoleError(256, "No permission")

	ErrDisconnect = NewJMSGuacamoleError(1009, "Disconnect by client")
)
