package tunnel

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/jumpserver/koko/pkg/lion/gateway"
	"github.com/jumpserver/koko/pkg/lion/guacd"
)

func TestSVNCConnectionError(t *testing.T) {
	for _, fallback := range []JMSGuacamoleError{ErrAPIFailed, ErrGatewayFailed} {
		if got := connectionError(gateway.ErrSVNCAuth, fallback); got.code != 769 {
			t.Fatalf("expected authentication error, got %v", got)
		}
		if got := connectionError(io.EOF, fallback); got != fallback {
			t.Fatalf("expected %v, got %v", fallback, got)
		}
	}
}

func TestSVNCForwardErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "dial", Err: io.EOF}, "SVNC-1001"},
		{context.DeadlineExceeded, "SVNC-1002"},
		{fmt.Errorf("%w: %w", gateway.ErrSVNCGateway, gateway.ErrSVNCAuth), "SVNC-1003"},
		{gateway.ErrSVNCHandshake, "SVNC-1004"},
		{gateway.ErrSVNCAuth, "SVNC-2001"},
		{gateway.ConfirmationError("SVNC-5001"), "SVNC-5001"},
		{gateway.ErrSVNCHostKey, "SVNC-2002"},
		{gateway.ErrSVNCDesktop, "SVNC-3001"},
		{fmt.Errorf("%w: %w", gateway.ErrSVNCDesktop, gateway.ErrSVNCLogin), "SVNC-3002"},
		{gateway.ErrSVNCRFBAuth, "SVNC-3003"},
		{io.EOF, "SVNC-0000"},
	} {
		if got := svncConnectionError(fmt.Errorf("private target: %w", tc.err)); got.msg != tc.want {
			t.Errorf("%v: got %q, want %q", tc.err, got.msg, tc.want)
		}
	}
}

func TestGuacdErrorInstruction(t *testing.T) {
	for _, tc := range []struct {
		message string
		code    string
	}{
		{"Security negotiation failed (wrong security type?)", "769"},
		{"Authentication failure (invalid credentials?)", "769"},
		{"Server refused connection (wrong security type?)", "519"},
		{"Upstream error.", "515"},
	} {
		t.Run(tc.message, func(t *testing.T) {
			want := guacd.NewInstruction(guacd.InstructionServerError, tc.message, tc.code)
			err := fmt.Errorf("connect: %w", &guacd.ProtocolError{Instruction: want})
			got := guacdErrorInstruction(err)
			if got.String() != want.String() {
				t.Fatalf("error instruction = %q, want %q", got.String(), want.String())
			}
		})
	}
}

func TestGuacdErrorInstructionFallback(t *testing.T) {
	got := guacdErrorInstruction(io.EOF)
	if got.String() != ErrGuacamoleServer.String() {
		t.Fatalf("error instruction = %q, want guacamole service error", got.String())
	}
}
