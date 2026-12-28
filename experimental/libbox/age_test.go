package libbox

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/armor"
)

func encryptAgeForTest(t *testing.T, plaintext []byte, armored bool, recipients ...age.Recipient) []byte {
	t.Helper()
	var buf bytes.Buffer
	var armorWriter interface{ Close() error }
	dst := &buf
	var writer *bytes.Buffer = dst
	var out interface {
		Write([]byte) (int, error)
		Close() error
	}
	var err error
	if armored {
		aw := armor.NewWriter(writer)
		armorWriter = aw
		out, err = age.Encrypt(aw, recipients...)
	} else {
		out, err = age.Encrypt(writer, recipients...)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err = out.Write(plaintext); err != nil {
		t.Fatal(err)
	}
	if err = out.Close(); err != nil {
		t.Fatal(err)
	}
	if armorWriter != nil {
		if err = armorWriter.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func TestDecryptAgeX25519AndHybrid(t *testing.T) {
	x25519Identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	hybridIdentity, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	wrongIdentity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte(`{"log":{"level":"info"},"outbounds":[{"type":"direct","tag":"direct"}]}`)

	cases := []struct {
		name       string
		armored    bool
		recipient  age.Recipient
		secretKey  string
		prefixBOM  bool
		prefixCRLF bool
	}{
		{
			name:      "x25519 armored",
			armored:   true,
			recipient: x25519Identity.Recipient(),
			secretKey: x25519Identity.String(),
		},
		{
			name:      "x25519 binary",
			armored:   false,
			recipient: x25519Identity.Recipient(),
			secretKey: x25519Identity.String(),
		},
		{
			name:      "mlkem768-x25519 armored",
			armored:   true,
			recipient: hybridIdentity.Recipient(),
			secretKey: hybridIdentity.String(),
		},
		{
			name:      "mlkem768-x25519 binary",
			armored:   false,
			recipient: hybridIdentity.Recipient(),
			secretKey: hybridIdentity.String(),
		},
		{
			name:       "armored with BOM, comments, whitespace, lowercase key",
			armored:    true,
			recipient:  hybridIdentity.Recipient(),
			secretKey:  "# created: 2026-01-01\r\n  " + strings.ToLower(hybridIdentity.String()) + "  \r\n",
			prefixBOM:  true,
			prefixCRLF: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ciphertext := encryptAgeForTest(t, plaintext, tc.armored, tc.recipient)
			if tc.prefixCRLF {
				ciphertext = append([]byte("\r\n  "), ciphertext...)
			}
			if tc.prefixBOM {
				ciphertext = append([]byte{0xEF, 0xBB, 0xBF}, ciphertext...)
			}
			if !IsAgeEncrypted(ciphertext) {
				t.Fatalf("expected IsAgeEncrypted=true")
			}
			got, err := DecryptAge(ciphertext, tc.secretKey)
			if err != nil {
				t.Fatalf("DecryptAge failed: %v", err)
			}
			if !bytes.Equal(got, plaintext) {
				t.Fatalf("plaintext mismatch: got %q, want %q", got, plaintext)
			}
		})
	}

	armored := encryptAgeForTest(t, plaintext, true, x25519Identity.Recipient())
	if _, err := DecryptAge(armored, ""); err == nil || !strings.Contains(err.Error(), "age-encrypted") {
		t.Fatalf("expected missing key error, got: %v", err)
	}
	if _, err := DecryptAge(armored, wrongIdentity.String()); err == nil {
		t.Fatalf("expected wrong key decryption error")
	}
	if _, err := DecryptAge(plaintext, x25519Identity.String()); err == nil || !strings.Contains(err.Error(), "not age-encrypted") {
		t.Fatalf("expected non-encrypted error when key is configured, got: %v", err)
	}
	if _, err := DecryptAge(armored, "not-a-valid-key"); err == nil || !strings.Contains(err.Error(), "invalid Age secret key") {
		t.Fatalf("expected invalid key error, got: %v", err)
	}
	gotPlain, err := DecryptAge(plaintext, "")
	if err != nil || !bytes.Equal(gotPlain, plaintext) {
		t.Fatalf("expected plaintext passthrough, got %q, %v", gotPlain, err)
	}
}

func TestHTTPClientAgeDecryption(t *testing.T) {
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	plaintext := `{"outbounds":[{"type":"direct","tag":"direct"}]}`
	encrypted := encryptAgeForTest(t, []byte(plaintext), true, identity.Recipient())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/encrypted":
			_, _ = w.Write(encrypted)
		case "/plain":
			_, _ = w.Write([]byte(plaintext))
		case "/error":
			http.Error(w, "subscription expired", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewHTTPClient()
	defer client.Close()

	// Encrypted response with valid key succeeds.
	req := client.NewRequest()
	if err := req.SetURL(server.URL + "/encrypted"); err != nil {
		t.Fatal(err)
	}
	req.SetAgeSecretKey(identity.String())
	resp, err := req.Execute()
	if err != nil {
		t.Fatal(err)
	}
	content, err := resp.GetContent()
	if err != nil {
		t.Fatal(err)
	}
	if content.Value != plaintext {
		t.Fatalf("got %q, want %q", content.Value, plaintext)
	}

	// Encrypted response without key returns a helpful error.
	reqMissing := client.NewRequest()
	if err := reqMissing.SetURL(server.URL + "/encrypted"); err != nil {
		t.Fatal(err)
	}
	respMissing, err := reqMissing.Execute()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := respMissing.GetContent(); err == nil || !strings.Contains(err.Error(), "age-encrypted") {
		t.Fatalf("expected age-encrypted error, got: %v", err)
	}

	// Non-200 HTTP response preserves original HTTP error even when Age key is set.
	reqErr := client.NewRequest()
	if err := reqErr.SetURL(server.URL + "/error"); err != nil {
		t.Fatal(err)
	}
	reqErr.SetAgeSecretKey(identity.String())
	if _, err := reqErr.Execute(); err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "subscription expired") {
		t.Fatalf("expected HTTP 403 error body, got: %v", err)
	}

	// Plaintext response without key continues working normally.
	reqPlain := client.NewRequest()
	if err := reqPlain.SetURL(server.URL + "/plain"); err != nil {
		t.Fatal(err)
	}
	respPlain, err := reqPlain.Execute()
	if err != nil {
		t.Fatal(err)
	}
	plainContent, err := respPlain.GetContent()
	if err != nil || plainContent.Value != plaintext {
		t.Fatalf("got %v, %v", plainContent, err)
	}

	// UTF-8 BOM on Age secret key works, and malformed keys never echo secret material in errors.
	bomKey := "\uFEFF" + identity.String()
	if err := ValidateAgeSecretKey(bomKey); err != nil {
		t.Fatalf("ValidateAgeSecretKey with UTF-8 BOM failed: %v", err)
	}
	// Single-line UI inputs collapse newlines of `age-keygen` output into spaces.
	collapsedPaste := "# created: 2026-12-28T00:00:00Z # public key: " + identity.Recipient().String() + " " + identity.String()
	if err := ValidateAgeSecretKey(collapsedPaste); err != nil {
		t.Fatalf("ValidateAgeSecretKey with collapsed single-line paste failed: %v", err)
	}
	if decrypted, err := DecryptAge(encrypted, collapsedPaste); err != nil || string(decrypted) != plaintext {
		t.Fatalf("DecryptAge with collapsed single-line paste failed: got %q, %v", decrypted, err)
	}
	if err := ValidateAgeSecretKey("# created: 2026-12-28T00:00:00Z # public key: " + identity.Recipient().String()); err == nil || !strings.Contains(err.Error(), "empty Age secret key") {
		t.Fatalf("expected empty Age secret key error for comment-only paste, got: %v", err)
	}
	// Multi-line files still ignore commented-out keys.
	if err := ValidateAgeSecretKey("# " + identity.String() + "\n# another comment\n"); err == nil || !strings.Contains(err.Error(), "empty Age secret key") {
		t.Fatalf("expected empty Age secret key error for multi-line commented-out key, got: %v", err)
	}
	leakedNeedle := "SENSITIVE-SECRET-PAYLOAD-12345"
	if err := ValidateAgeSecretKey("XAGE-SECRET-KEY-" + leakedNeedle); err == nil {
		t.Fatal("expected invalid key error")
	} else if strings.Contains(err.Error(), leakedNeedle) {
		t.Fatalf("error leaked raw secret key material: %v", err)
	}
	if err := ValidateAgeSecretKey("AGE-SECRET-KEY-1" + leakedNeedle); err == nil {
		t.Fatal("expected malformed bech32 key error")
	} else if strings.Contains(err.Error(), leakedNeedle) {
		t.Fatalf("malformed identity error leaked raw secret key material: %v", err)
	}

	// WriteTo and WriteToWithProgress honor SetAgeSecretKey.
	outPath := t.TempDir() + "/profile.json"
	reqWrite := client.NewRequest()
	if err := reqWrite.SetURL(server.URL + "/encrypted"); err != nil {
		t.Fatal(err)
	}
	reqWrite.SetAgeSecretKey(bomKey)
	respWrite, err := reqWrite.Execute()
	if err != nil {
		t.Fatal(err)
	}
	if err := respWrite.WriteTo(outPath); err != nil {
		t.Fatalf("WriteTo with Age key failed: %v", err)
	}
	written, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != plaintext {
		t.Fatalf("WriteTo content = %q, want %q", string(written), plaintext)
	}
}
