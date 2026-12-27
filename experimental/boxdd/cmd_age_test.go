package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/armor"
)

func TestRunDecryptAge(t *testing.T) {
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	plaintext := `{"outbounds":[{"type":"direct","tag":"direct"}]}`

	var ciphertext bytes.Buffer
	armored := armor.NewWriter(&ciphertext)
	w, err := age.Encrypt(armored, identity.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte(plaintext)); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	if err = armored.Close(); err != nil {
		t.Fatal(err)
	}

	payload, err := json.Marshal(ageDecryptRequest{
		SecretKey:  identity.String(),
		DataBase64: base64.StdEncoding.EncodeToString(ciphertext.Bytes()),
	})
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if err := runDecryptAge(bytes.NewReader(payload), &stdout); err != nil {
		t.Fatalf("runDecryptAge failed: %v", err)
	}
	if stdout.String() != plaintext {
		t.Fatalf("got %q, want %q", stdout.String(), plaintext)
	}

	missingKeyPayload, err := json.Marshal(ageDecryptRequest{
		SecretKey:  "",
		DataBase64: base64.StdEncoding.EncodeToString(ciphertext.Bytes()),
	})
	if err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := runDecryptAge(bytes.NewReader(missingKeyPayload), &stdout); err == nil || !strings.Contains(err.Error(), "age-encrypted") {
		t.Fatalf("expected missing key error, got: %v", err)
	}
}
