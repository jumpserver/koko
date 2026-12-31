package model

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestPublishReplayManifestRejectsPath(t *testing.T) {
	if err := PublishReplayManifest(t.TempDir(), "./session", []byte("{}"), nil); err == nil {
		t.Fatal("accepted a path as a replay session ID")
	}
}

func TestReplaySigner(t *testing.T) {
	cfg := TerminalConfig{TerminalID: "recorder"}
	manifest := []byte("{\"id\":\"session\",\"signature_version\":1}\n")
	if _, err := cfg.ReplaySigner()("session", manifest, nil); err == nil {
		t.Fatal("missing terminal key was accepted")
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cfg.HostKey = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	sig, err := cfg.ReplaySigner()("session", manifest, nil)
	if err != nil {
		t.Fatal(err)
	}
	if verifiedReplayClaims(t, &key.PublicKey, sig, manifest)["terminal_id"] != "recorder" {
		t.Fatal("missing signing provenance")
	}
	retry := cfg
	retry.TerminalID = "uploader"
	reused, err := retry.ReplaySigner()("session", manifest, sig)
	if err != nil || len(reused) == 0 || &reused[0] != &sig[0] {
		t.Fatal("retry did not reuse the verified signature")
	}
	repaired, err := cfg.ReplaySigner()("session", manifest, append(sig, '\n'))
	if err != nil || len(repaired) != len(sig) {
		t.Fatal("retry did not replace a malformed signature")
	}
	cfg.TerminalID = ""
	manifest = append(manifest, ' ')
	changed, err := cfg.ReplaySigner()("session", manifest, sig)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := verifiedReplayClaims(t, &key.PublicKey, changed, manifest)["terminal_id"]; ok {
		t.Fatal("missing signing provenance must be omitted")
	}
}

func TestReplayCertificate(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{
		Subject: pkix.Name{CommonName: "Recording CA"}, SerialNumber: big.NewInt(1),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	leaf := &x509.Certificate{
		Subject: pkix.Name{CommonName: "JumpServer Recording Signing"}, SerialNumber: big.NewInt(2),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		NotBefore: root.NotBefore, NotAfter: root.NotAfter,
	}
	issue := func(cert *x509.Certificate, public *rsa.PublicKey) string {
		der, err := x509.CreateCertificate(rand.Reader, cert, root, public, ca)
		if err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(der)
	}
	chain := []string{issue(leaf, &key.PublicKey), issue(root, &ca.PublicKey)}
	cfg := TerminalConfig{HostKey: string(pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	})), ReplayCertificate: chain}
	manifest := []byte(`{"id":"session","signature_version":1}`)
	checkReplayFormatChanges(t, cfg, ca, manifest)
	sig, err := cfg.ReplaySigner()("session", manifest, nil)
	if err != nil {
		t.Fatal(err)
	}
	claims := verifiedReplayClaims(t, &key.PublicKey, sig, manifest)
	header, err := base64.RawURLEncoding.DecodeString(strings.Split(string(sig), ".")[0])
	var protected struct{ X5C []string }
	if err != nil || json.Unmarshal(header, &protected) != nil || len(protected.X5C) != 2 ||
		protected.X5C[0] != chain[0] || claims["version"] != float64(1) || claims["public_key"] != nil {
		t.Fatal("expected a protected certificate chain and v1 claims")
	}
	leaf.SerialNumber = big.NewInt(3)
	cfg.ReplayCertificate = []string{issue(leaf, &key.PublicKey), chain[1]}
	if retried, err := cfg.ReplaySigner()("session", manifest, sig); err != nil || string(retried) != string(sig) {
		t.Fatal("retry replaced the original signing certificate")
	}
	renewed := cfg
	wrongKey := issue(leaf, &ca.PublicKey)
	leaf.NotAfter = time.Now().Add(-time.Minute)
	expired := []string{issue(leaf, &key.PublicKey), chain[1]}
	cfg.ReplayCertificate = expired
	refreshes := 0
	sign := cfg.ReplaySignerWithRefresh(func() (TerminalConfig, error) {
		refreshes++
		return renewed, nil
	})
	if retried, err := sign("session", manifest, sig); err != nil || string(retried) != string(sig) || refreshes != 0 {
		t.Fatal("existing valid signature depends on the current certificate")
	}
	fresh, err := sign("session", manifest, nil)
	if err != nil || refreshes != 1 {
		t.Fatalf("sign after renewal: %v, refreshes: %d", err, refreshes)
	}
	if verifiedReplayClaims(t, &key.PublicKey, fresh, manifest)["public_key"] != nil {
		t.Fatal("renewal dropped the certificate")
	}
	for _, missing := range [][]string{nil, {}, expired} {
		renewed.ReplayCertificate = missing
		refreshes = 0
		if _, err := sign("session", manifest, nil); err == nil || refreshes != 1 {
			t.Fatal("failed renewal must stop after one refresh without downgrading")
		}
	}
	for _, bad := range [][]string{{}, {wrongKey, chain[1]}, expired, {chain[0], "invalid"}} {
		cfg.ReplayCertificate = bad
		if _, err := cfg.ReplaySigner()("session", manifest, nil); err == nil {
			t.Fatal("invalid enrollment silently downgraded")
		}
	}
}

func checkReplayFormatChanges(t *testing.T, cfg TerminalConfig, other *rsa.PrivateKey, manifest []byte) {
	t.Helper()
	legacy := TerminalConfig{HostKey: cfg.HostKey}
	unrelated := TerminalConfig{HostKey: string(pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(other),
	}))}
	for _, transition := range []struct{ from, to TerminalConfig }{{legacy, cfg}, {cfg, legacy}} {
		dir := t.TempDir()
		if err := PublishReplayManifest(dir, "session", manifest, transition.from.ReplaySigner()); err != nil {
			t.Fatal(err)
		}
		check := transition.to.ReplaySigner().CheckStoredSignature
		if err := check(dir, "session", manifest); err != nil {
			t.Fatal("same-key format change rejected the original signature", err)
		}
		if err := check(dir, "session", append(manifest, ' ')); err == nil {
			t.Fatal("accepted a changed manifest")
		}
		if err := unrelated.ReplaySigner().CheckStoredSignature(dir, "session", manifest); err == nil {
			t.Fatal("accepted an unrelated key")
		}
	}
}

func verifiedReplayClaims(t *testing.T, key *rsa.PublicKey, sig, manifest []byte) map[string]any {
	t.Helper()
	parts := strings.Split(string(sig), ".")
	if len(parts) != 3 {
		t.Fatal("expected compact JWS")
	}
	decode := base64.RawURLEncoding.DecodeString
	header, err := decode(parts[0])
	var protected map[string]any
	if err != nil || json.Unmarshal(header, &protected) != nil || protected["alg"] != "PS256" {
		t.Fatal("expected a PS256 signature")
	}
	value, err := decode(parts[2])
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	opts := &rsa.PSSOptions{SaltLength: sha256.Size}
	if err != nil || rsa.VerifyPSS(key, crypto.SHA256, hash[:], value, opts) != nil {
		t.Fatal("invalid manifest signature")
	}
	payload, err := decode(parts[1])
	var claims map[string]any
	if err != nil || json.Unmarshal(payload, &claims) != nil || claims["session_id"] != "session" ||
		claims["meta_sha256"] != fmt.Sprintf("%x", sha256.Sum256(manifest)) {
		t.Fatal("signature does not bind the session and raw manifest bytes")
	}
	return claims
}
