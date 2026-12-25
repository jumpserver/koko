package session

import (
	"testing"

	"github.com/jumpserver/koko/sdk-go/model"
)

func TestDesktopTextInputMatchesConnectedTransport(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, transport, textInput string
		applet                               *model.AppletOption
		virtual                              *model.VirtualAppContainer
	}{
		{name: "RDP desktop", protocol: rdp, transport: rdp, textInput: "clipboard"},
		{name: "VNC desktop", protocol: vnc, transport: vnc, textInput: "keys"},
		{name: "SVNC desktop", protocol: TypeSVNC, transport: vnc, textInput: "keys"},
		{name: "remote app", protocol: "mysql", transport: rdp, textInput: "clipboard", applet: &model.AppletOption{}},
		{name: "virtual app", protocol: "http", transport: vnc, textInput: "keys", virtual: &model.VirtualAppContainer{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := TunnelSession{
				Protocol: tc.protocol, AppletOpts: tc.applet, VirtualAppOpts: tc.virtual,
				Asset: &model.Asset{}, Account: &model.Account{}, User: &model.User{}, ActionPerm: &ActionPermission{},
			}
			conf, capabilities := s.DesktopConfiguration()
			if conf.Protocol != tc.transport || capabilities.TextInput != tc.textInput {
				t.Fatalf("got transport %q with text input %q", conf.Protocol, capabilities.TextInput)
			}
		})
	}
}
