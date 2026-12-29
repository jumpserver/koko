package model

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	ReplaySignatureVersion  = 1
	MaxReplayManifestBytes  = 16 << 20
	maxReplaySignatureBytes = 16 << 10
	SuffixPendingManifest   = SuffixReplayJson + ".pending"
)

// PS256 requires a salt as long as the SHA-256 digest (RFC 7518, section 3.5).
var replayPSSOptions = &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}

var errReplayCertificate = errors.New("invalid replay signing certificate")

// ReplaySigner signs the exact bytes of the final manifest, including any trailing newline.
type ReplaySigner func(sessionID string, manifest, previous []byte) ([]byte, error)

// ReplaySigner signs V5 recordings with the Terminal key, including on older Cores.
// A missing or invalid key fails the upload instead of publishing an unsigned manifest.
func (c TerminalConfig) ReplaySigner() ReplaySigner {
	hostKey, terminalID, chain := c.HostKey, c.TerminalID, c.ReplayCertificate
	return func(sessionID string, manifest, previous []byte) ([]byte, error) {
		raw, err := ssh.ParseRawPrivateKey([]byte(hostKey))
		if err != nil {
			return nil, errors.New("cannot parse terminal replay signing key")
		}
		key, ok := raw.(*rsa.PrivateKey)
		if !ok || key.N.BitLen() < 2048 {
			return nil, errors.New("replay signing requires an RSA terminal key of at least 2048 bits")
		}
		return signReplay(key, terminalID, sessionID, manifest, previous, chain)
	}
}

// ReplaySignerWithRefresh retries once if a long-running session outlives its
// certificate. Reload the key and chain together, and require a certificate
// even if the refreshed Core configuration omits it.
func (c TerminalConfig) ReplaySignerWithRefresh(refresh func() (TerminalConfig, error)) ReplaySigner {
	sign := c.ReplaySigner()
	return func(sessionID string, manifest, previous []byte) ([]byte, error) {
		sig, err := sign(sessionID, manifest, previous)
		if !errors.Is(err, errReplayCertificate) || refresh == nil {
			return sig, err
		}
		latest, fetchErr := refresh()
		if fetchErr != nil {
			return nil, errors.New("cannot refresh replay signing certificate")
		}
		if len(latest.ReplayCertificate) == 0 {
			return nil, err
		}
		return latest.ReplaySigner()(sessionID, manifest, previous)
	}
}

// ValidReplaySessionID checks that an ID can be used as a single replay filename stem.
func ValidReplaySessionID(id string) bool {
	return filepath.IsLocal(id) && !strings.ContainsAny(id, "./\\")
}

func readReplayFile(dir, name string, limit int64) ([]byte, error) {
	f, err := os.OpenInRoot(dir, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit+1))
}

// CheckStoredSignature requires the signer to authenticate and reuse the
// existing sidecar. A retry must never replace it with a fresh signature.
func (sign ReplaySigner) CheckStoredSignature(dir, sessionID string, manifest []byte) error {
	if sign == nil || !ValidReplaySessionID(sessionID) {
		return errors.New("missing replay signer or invalid session ID")
	}
	previous, err := readReplayFile(dir, sessionID+SuffixReplaySig, maxReplaySignatureBytes)
	if err != nil {
		return err
	}
	if len(previous) == 0 || len(previous) > maxReplaySignatureBytes {
		return errors.New("invalid replay signature size")
	}
	sig, err := sign(sessionID, manifest, previous)
	if err != nil {
		return err
	}
	if !bytes.Equal(sig, previous) {
		return errors.New("stored replay signature does not match the recording")
	}
	return nil
}

// ResumeReplayManifest runs after the caller has checked all part digests.
// Complete an interrupted rename only for the exact bytes that were verified.
func (sign ReplaySigner) ResumeReplayManifest(dir, id string, manifest []byte) error {
	if err := sign.CheckStoredSignature(dir, id, manifest); err != nil {
		return err
	}
	pending, err := readReplayFile(dir, id+SuffixPendingManifest, MaxReplayManifestBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(pending, manifest) {
		return errors.New("pending replay manifest changed")
	}
	return commitReplayManifest(dir, id)
}

// PublishReplayManifest preserves the exact final manifest before exposing its
// signature. An interrupted publication can then be resumed without re-signing.
func PublishReplayManifest(dir, sessionID string, manifest []byte, sign ReplaySigner) error {
	if !ValidReplaySessionID(sessionID) {
		return errors.New("invalid replay session ID")
	}
	if len(manifest) > MaxReplayManifestBytes {
		return errors.New("replay manifest exceeds size limit")
	}
	if sign == nil {
		if err := writeReplayFile(filepath.Join(dir, sessionID+SuffixReplayJson), manifest); err != nil {
			return err
		}
		return syncReplayDir(dir)
	}
	if err := stageReplaySignature(dir, sessionID, manifest, sign); err != nil {
		return err
	}
	return commitReplayManifest(dir, sessionID)
}

func stageReplaySignature(dir, sessionID string, manifest []byte, sign ReplaySigner) error {
	name := sessionID + SuffixReplaySig
	previous, err := readReplayFile(dir, name, maxReplaySignatureBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	exists := err == nil
	sig, err := sign(sessionID, manifest, previous)
	if err != nil {
		return err
	}
	if len(sig) == 0 || len(sig) > maxReplaySignatureBytes {
		return errors.New("invalid replay signature size")
	}
	if exists && !bytes.Equal(sig, previous) {
		return errors.New("cannot replace an existing replay signature")
	}
	pending := filepath.Join(dir, sessionID+SuffixPendingManifest)
	if err = writeReplayFile(pending, manifest); err != nil {
		return err
	}
	if err = syncReplayDir(dir); err != nil {
		return err
	}
	if exists {
		return nil
	}
	return writeReplayFile(filepath.Join(dir, name), sig)
}

func commitReplayManifest(dir, id string) error {
	if err := os.Rename(filepath.Join(dir, id+SuffixPendingManifest), filepath.Join(dir, id+SuffixReplayJson)); err != nil {
		return err
	}
	return syncReplayDir(dir)
}

func syncReplayDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func writeReplayFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".replay-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

type replayClaims struct {
	Version    int    `json:"version"`
	SessionID  string `json:"session_id"`
	TerminalID string `json:"terminal_id,omitempty"`
	SignedAt   string `json:"signed_at"`
	MetaSHA256 string `json:"meta_sha256"`
	PublicKey  string `json:"public_key,omitempty"`
}

func parseReplayChain(chain []string, at time.Time) ([]*x509.Certificate, error) {
	if len(chain) < 2 || len(chain) > 6 {
		return nil, errors.New("missing or oversized replay certificate chain")
	}
	certs := make([]*x509.Certificate, len(chain))
	size := 0
	for i, encoded := range chain {
		size += len(encoded)
		if size > 10000 {
			return nil, errors.New("replay certificate chain too large")
		}
		der, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || base64.StdEncoding.EncodeToString(der) != encoded {
			return nil, errors.New("invalid replay certificate encoding")
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		if !at.Before(cert.NotAfter) {
			return nil, errors.New("expired replay certificate")
		}
		certs[i] = cert
	}
	return certs, nil
}

// A nil chain denotes a legacy Core. An explicit empty chain denotes a failed
// enrollment, which must not turn a certificate signature into a bare key.
func checkReplayCertificate(chain []string, spki []byte, at time.Time) error {
	certs, err := parseReplayChain(chain, at)
	if err != nil {
		return err
	}
	leaf := certs[0]
	if !bytes.Equal(leaf.RawSubjectPublicKeyInfo, spki) || leaf.IsCA ||
		leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return errors.New("replay certificate does not match the Terminal signing key")
	}
	opts := x509.VerifyOptions{
		Roots: x509.NewCertPool(), Intermediates: x509.NewCertPool(), CurrentTime: at,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}
	opts.Roots.AddCert(certs[len(certs)-1])
	for _, cert := range certs[1 : len(certs)-1] {
		opts.Intermediates.AddCert(cert)
	}
	paths, err := leaf.Verify(opts)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if slices.EqualFunc(path, certs, (*x509.Certificate).Equal) {
			return nil
		}
	}
	return errors.New("unexpected replay certificate order")
}

func replayHeader(spki []byte, chain []string) ([]byte, error) {
	fingerprint := sha256.Sum256(spki)
	protected := map[string]any{
		"alg": "PS256", "typ": "JMS-REPLAY", "kid": hex.EncodeToString(fingerprint[:]),
	}
	if chain != nil {
		protected["x5c"] = chain
	}
	return json.Marshal(protected)
}

// Reuse only a signature made with this key over the same session and bytes.
func (claims replayClaims) matches(key *rsa.PublicKey, spki, previous []byte) bool {
	// Go's strict base64 decoder still accepts line breaks, unlike compact JWS.
	if len(previous) > maxReplaySignatureBytes || bytes.ContainsAny(previous, "\r\n") {
		return false
	}
	parts := strings.SplitN(string(previous), ".", 3)
	if len(parts) != 3 {
		return false
	}
	decode := base64.RawURLEncoding.Strict().DecodeString
	payload, err := decode(parts[1])
	var old replayClaims
	if err != nil || json.Unmarshal(payload, &old) != nil {
		return false
	}
	// A different component can retry the upload. Keep the original signing
	// time and source when the signed session, key and manifest still match.
	claims.SignedAt, claims.TerminalID = old.SignedAt, old.TerminalID
	// A Core upgrade may have added certificates since this recording was
	// signed. Match the original format against the current Terminal key.
	if old.PublicKey != "" {
		claims.PublicKey = base64.RawURLEncoding.EncodeToString(spki)
	}
	signedAt, err := time.Parse(time.RFC3339, old.SignedAt)
	if err != nil || claims != old {
		return false
	}
	sig, err := decode(parts[2])
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err != nil || rsa.VerifyPSS(key, crypto.SHA256, hash[:], sig, replayPSSOptions) != nil {
		return false
	}
	// A certificate can be renewed between retries. Check the original chain
	// at the original signing time, only after authenticating it with our key.
	header, err := decode(parts[0])
	if err != nil {
		return false
	}
	var protected struct {
		Chain []string `json:"x5c"`
	}
	if claims.PublicKey == "" {
		if json.Unmarshal(header, &protected) != nil || checkReplayCertificate(protected.Chain, spki, signedAt) != nil {
			return false
		}
	}
	expected, err := replayHeader(spki, protected.Chain)
	return err == nil && bytes.Equal(header, expected)
}

func signReplay(key *rsa.PrivateKey, terminalID, sessionID string, manifest, previous []byte, chain []string) ([]byte, error) {
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	encode := base64.RawURLEncoding.EncodeToString
	digest := sha256.Sum256(manifest)
	claims := replayClaims{
		Version: ReplaySignatureVersion, SessionID: sessionID, TerminalID: terminalID,
		MetaSHA256: hex.EncodeToString(digest[:]),
	}
	if len(previous) > 0 && claims.matches(&key.PublicKey, spki, previous) {
		return previous, nil
	}
	now := time.Now().UTC()
	if chain == nil {
		claims.PublicKey = encode(spki)
	} else {
		if err := checkReplayCertificate(chain, spki, now); err != nil {
			return nil, fmt.Errorf("%w: %w", errReplayCertificate, err)
		}
	}
	header, err := replayHeader(spki, chain)
	if err != nil {
		return nil, err
	}
	claims.SignedAt = now.Format(time.RFC3339)
	payload, err := json.Marshal(claims)
	if err != nil {
		return nil, err
	}
	input := encode(header) + "." + encode(payload)
	hash := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, hash[:], replayPSSOptions)
	if err != nil {
		return nil, err
	}
	return []byte(input + "." + encode(signature)), nil
}
