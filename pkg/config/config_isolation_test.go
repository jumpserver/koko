package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestApplyInstanceDataIsolation(t *testing.T) {
	root := t.TempDir()
	defaultData := filepath.Join(root, "data")
	defaultCerts := filepath.Join(defaultData, "certs")
	cfg := Config{
		Name:                "[KoKo]-pod/0",
		IsolateInstanceData: true,
		RootPath:            root,
		DataFolderPath:      defaultData,
		CertsFolderPath:     defaultCerts,
		ChenStateDir:        filepath.Join(defaultData, "chen"),
	}
	if err := cfg.applyInstanceDataIsolation(true); err != nil {
		t.Fatal(err)
	}
	wantData := filepath.Join(defaultData, "instances", "KoKo_-pod_0")
	if cfg.DataFolderPath != wantData {
		t.Fatalf("DataFolderPath = %q, want %q", cfg.DataFolderPath, wantData)
	}
	if cfg.AccessKeyFilePath != filepath.Join(wantData, "keys", ".access_key") {
		t.Fatalf("unexpected AccessKeyFilePath: %q", cfg.AccessKeyFilePath)
	}
	if cfg.ChenStateDir != filepath.Join(wantData, "chen") {
		t.Fatalf("unexpected ChenStateDir: %q", cfg.ChenStateDir)
	}
	if cfg.CertsFolderPath != defaultCerts {
		t.Fatalf("CertsFolderPath must remain shared: got %q, want %q", cfg.CertsFolderPath, defaultCerts)
	}
	if !haveDir(cfg.FTPFileFolderPath) {
		t.Fatalf("FTPFileFolderPath not created: %q", cfg.FTPFileFolderPath)
	}

	hostname, err := os.Hostname()
	if err != nil || sanitizeInstanceDirName(hostname) == "" {
		t.Skipf("hostname unavailable for fallback check: %q %v", hostname, err)
	}
	fallbackCfg := Config{
		Name:                "[KoKo]-random-suffix",
		IsolateInstanceData: true,
		RootPath:            root,
		DataFolderPath:      defaultData,
		CertsFolderPath:     defaultCerts,
	}
	if err := fallbackCfg.applyInstanceDataIsolation(false); err != nil {
		t.Fatal(err)
	}
	wantFallback := filepath.Join(defaultData, "instances", sanitizeInstanceDirName(hostname))
	if fallbackCfg.DataFolderPath != wantFallback {
		t.Fatalf("fallback DataFolderPath = %q, want %q", fallbackCfg.DataFolderPath, wantFallback)
	}
}
