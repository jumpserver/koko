package proxy

import (
	"sync"
	"testing"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/i18n"
)

func TestIsPasswordPromptLocalized(t *testing.T) {
	prev := config.GlobalConfig
	config.GlobalConfig = &config.Config{RootPath: "../..", LanguageCode: "en"}
	i18n.Initial()
	localizedPromptsOnce = sync.Once{}
	defer func() {
		config.GlobalConfig = prev
		localizedPromptsOnce = sync.Once{}
	}()

	for _, tt := range []struct {
		name   string
		prompt string
		want   bool
	}{
		{"en sudo", "[sudo] password for user: ", true},
		{"en git", "Password for 'https://user@example.com': ", true},
		{"pt_BR sudo", "[sudo] senha para user: ", true},
		{"pt_BR sudo domain user", "[sudo] senha para user@example.com: ", true},
		{"pt SSSD", "Palavra Passe: ", true},
		{"es sudo", "[sudo] contraseña para user: ", true},
		{"fr non-breaking space", "Mot de passe : ", true},
		{"fr sudo", "[sudo] Mot de passe de user : ", true},
		{"zh full-width colon", "密码： ", true},
		{"zh_Hant sudo", "[sudo] user 的密碼：", true},
		{"ja sudo", "[sudo] user のパスワード:", true},
		{"ko sudo", "[sudo] user 암호: ", true},
		{"ru sudo", "[sudo] пароль для user: ", true},
		{"vi", "Mật khẩu: ", true},
		{"shell prompt", "[user@senha ~]$ ", false},
		{"typed after prompt", "Senha: ls", false},
		{"unrelated text", "Palavra chave: ", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsPasswordPrompt(tt.prompt); got != tt.want {
				t.Fatalf("IsPasswordPrompt(%q) = %v, want %v", tt.prompt, got, tt.want)
			}
		})
	}
}
