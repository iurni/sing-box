package libbox

import (
	"bytes"
	"io"
	"strings"

	E "github.com/sagernet/sing/common/exceptions"

	"filippo.io/age"
	"filippo.io/age/armor"
)

const (
	ageBinaryHeader     = "age-encryption.org/v1\n"
	maxAgePlaintextSize = 64 * 1024 * 1024
)

func trimUTF8BOM(data []byte) []byte {
	return bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
}

func isArmoredAge(data []byte) bool {
	trimmed := bytes.TrimLeft(trimUTF8BOM(data), " \t\r\n")
	if !bytes.HasPrefix(trimmed, []byte(armor.Header)) {
		return false
	}
	rest := trimmed[len(armor.Header):]
	return len(rest) > 0 && (rest[0] == '\n' || rest[0] == '\r')
}

func isBinaryAge(data []byte) bool {
	return bytes.HasPrefix(data, []byte(ageBinaryHeader))
}

// IsAgeEncrypted reports whether content starts with an ASCII-armored or binary
// age v1 header.
func IsAgeEncrypted(content []byte) bool {
	return isArmoredAge(content) || isBinaryAge(content)
}

func parseAgeIdentities(secretKey string) ([]age.Identity, error) {
	normalized := strings.ReplaceAll(secretKey, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	var cleaned strings.Builder
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(trimmed), "AGE-SECRET-KEY-") {
			trimmed = strings.ToUpper(trimmed)
		}
		cleaned.WriteString(trimmed)
		cleaned.WriteByte('\n')
	}
	if cleaned.Len() == 0 {
		return nil, E.New("empty Age secret key")
	}
	identities, err := age.ParseIdentities(strings.NewReader(cleaned.String()))
	if err != nil {
		return nil, E.Cause(err, "invalid Age secret key")
	}
	return identities, nil
}

// ValidateAgeSecretKey checks that secretKey contains one or more valid X25519
// or MLKEM768-X25519 age identities.
func ValidateAgeSecretKey(secretKey string) error {
	_, err := parseAgeIdentities(secretKey)
	return err
}

// DecryptAge decrypts an ASCII-armored or binary age-encrypted payload using
// one or more X25519 or MLKEM768-X25519 identities.
func DecryptAge(content []byte, secretKey string) ([]byte, error) {
	trimmedKey := strings.TrimSpace(secretKey)
	armored := isArmoredAge(content)
	binary := !armored && isBinaryAge(content)
	if trimmedKey == "" {
		if armored || binary {
			return nil, E.New("remote profile is age-encrypted; configure an Age secret key")
		}
		return content, nil
	}
	identities, err := parseAgeIdentities(trimmedKey)
	if err != nil {
		return nil, err
	}
	if !armored && !binary {
		return nil, E.New("decrypt age content: response is not age-encrypted")
	}
	var reader io.Reader
	if armored {
		reader = armor.NewReader(bytes.NewReader(bytes.TrimLeft(trimUTF8BOM(content), " \t\r\n")))
	} else {
		reader = bytes.NewReader(content)
	}
	decryptedReader, err := age.Decrypt(reader, identities...)
	if err != nil {
		return nil, E.Cause(err, "decrypt age content")
	}
	limited := io.LimitReader(decryptedReader, maxAgePlaintextSize+1)
	plaintext, err := io.ReadAll(limited)
	if err != nil {
		return nil, E.Cause(err, "read decrypted age content")
	}
	if len(plaintext) > maxAgePlaintextSize {
		return nil, E.New("decrypted age content exceeds ", maxAgePlaintextSize, " bytes")
	}
	return plaintext, nil
}
