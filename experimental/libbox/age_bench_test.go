package libbox

import (
	"bytes"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/armor"
)

func benchBuildAgeSubscriptionPayload(targetBytes int) []byte {
	const entry = `{"type":"vless","tag":"node-example","server":"203.0.113.10","server_port":443,"uuid":"00000000-0000-4000-8000-000000000001","tls":{"enabled":true,"server_name":"example.com"}},`
	var sb strings.Builder
	sb.Grow(targetBytes + len(entry) + 64)
	sb.WriteString(`{"log":{"level":"info"},"outbounds":[`)
	for sb.Len() < targetBytes {
		sb.WriteString(entry)
	}
	sb.WriteString(`{"type":"direct","tag":"direct"}]}`)
	return []byte(sb.String())
}

func benchEncryptAge(b *testing.B, plaintext []byte, armored bool, recipient age.Recipient) []byte {
	b.Helper()
	var buf bytes.Buffer
	var (
		armorWriter interface{ Close() error }
		out         interface {
			Write([]byte) (int, error)
			Close() error
		}
		err error
	)
	if armored {
		aw := armor.NewWriter(&buf)
		armorWriter = aw
		out, err = age.Encrypt(aw, recipient)
	} else {
		out, err = age.Encrypt(&buf, recipient)
	}
	if err != nil {
		b.Fatal(err)
	}
	if _, err = out.Write(plaintext); err != nil {
		b.Fatal(err)
	}
	if err = out.Close(); err != nil {
		b.Fatal(err)
	}
	if armorWriter != nil {
		if err = armorWriter.Close(); err != nil {
			b.Fatal(err)
		}
	}
	return buf.Bytes()
}

func BenchmarkDecryptAgeX25519Armored(b *testing.B) {
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		b.Fatal(err)
	}
	plaintext := benchBuildAgeSubscriptionPayload(64 * 1024)
	ciphertext := benchEncryptAge(b, plaintext, true, identity.Recipient())
	secretKey := identity.String()

	b.ReportAllocs()
	b.SetBytes(int64(len(plaintext)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := DecryptAge(ciphertext, secretKey)
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(plaintext) {
			b.Fatalf("len = %d, want %d", len(got), len(plaintext))
		}
	}
	b.StopTimer()
}

func BenchmarkDecryptAgeX25519Binary(b *testing.B) {
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		b.Fatal(err)
	}
	plaintext := benchBuildAgeSubscriptionPayload(64 * 1024)
	ciphertext := benchEncryptAge(b, plaintext, false, identity.Recipient())
	secretKey := identity.String()

	b.ReportAllocs()
	b.SetBytes(int64(len(plaintext)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := DecryptAge(ciphertext, secretKey)
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(plaintext) {
			b.Fatalf("len = %d, want %d", len(got), len(plaintext))
		}
	}
	b.StopTimer()
}

func BenchmarkDecryptAgeHybridArmored(b *testing.B) {
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		b.Fatal(err)
	}
	plaintext := benchBuildAgeSubscriptionPayload(64 * 1024)
	ciphertext := benchEncryptAge(b, plaintext, true, identity.Recipient())
	secretKey := identity.String()

	b.ReportAllocs()
	b.SetBytes(int64(len(plaintext)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := DecryptAge(ciphertext, secretKey)
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != len(plaintext) {
			b.Fatalf("len = %d, want %d", len(got), len(plaintext))
		}
	}
	b.StopTimer()
}

func BenchmarkValidateAgeSecretKey(b *testing.B) {
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		b.Fatal(err)
	}
	// Realistic single-line collapsed paste from mobile/desktop secret inputs.
	pastedKey := "\uFEFF# created: 2026-12-28T00:00:00Z # public key: " + identity.Recipient().String() + " " + identity.String()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := ValidateAgeSecretKey(pastedKey); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}
