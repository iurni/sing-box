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
	ageBinaryHeader      = "age-encryption.org/v1\n"
	maxAgePlaintextSize  = 64 * 1024 * 1024
	maxAgeCiphertextSize = 128 * 1024 * 1024
)

func trimUTF8BOM(data []byte) []byte {
	return bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
}

func trimUTF8BOMString(s string) string {
	return strings.TrimPrefix(s, "\uFEFF")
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

func isAgeSecretKeyToken(upper string) bool {
	return strings.HasPrefix(upper, "AGE-SECRET-KEY-1") || strings.HasPrefix(upper, "AGE-SECRET-KEY-PQ-1")
}

func parseAgeIdentities(secretKey string) ([]age.Identity, error) {
	normalized := strings.ReplaceAll(trimUTF8BOMString(secretKey), "\r\n", "\n")
	var cleaned strings.Builder
	if !strings.Contains(normalized, "\n") {
		// Single-line UI inputs (Windows SecretInput / Android singleLine TextField)
		// collapse newlines to spaces when users paste full `age-keygen` output
		// (`# created: ... # public key: age1... AGE-SECRET-KEY-1...`).
		trimmed := strings.TrimSpace(normalized)
		if trimmed != "" {
			if strings.HasPrefix(trimmed, "#") {
				for _, field := range strings.Fields(trimmed) {
					upper := strings.ToUpper(trimUTF8BOMString(field))
					if isAgeSecretKeyToken(upper) {
						cleaned.WriteString(upper)
						cleaned.WriteByte('\n')
					}
				}
			} else {
				for _, field := range strings.Fields(trimmed) {
					upper := strings.ToUpper(trimUTF8BOMString(field))
					if !isAgeSecretKeyToken(upper) {
						// Never echo raw key lines in errors because filippo.io/age's
						// ParseIdentities quotes unknown identity lines verbatim.
						return nil, E.New("invalid Age secret key: expected AGE-SECRET-KEY-1... or AGE-SECRET-KEY-PQ-1...")
					}
					cleaned.WriteString(upper)
					cleaned.WriteByte('\n')
				}
			}
		}
	} else {
		for _, line := range strings.Split(normalized, "\n") {
			trimmed := strings.TrimSpace(trimUTF8BOMString(line))
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			upper := strings.ToUpper(trimmed)
			if !isAgeSecretKeyToken(upper) {
				// Never echo raw key lines in errors because filippo.io/age's
				// ParseIdentities quotes unknown identity lines verbatim.
				return nil, E.New("invalid Age secret key: expected AGE-SECRET-KEY-1... or AGE-SECRET-KEY-PQ-1...")
			}
			cleaned.WriteString(upper)
			cleaned.WriteByte('\n')
		}
	}
	if cleaned.Len() == 0 {
		return nil, E.New("empty Age secret key")
	}
	identities, err := age.ParseIdentities(strings.NewReader(cleaned.String()))
	if err != nil {
		return nil, E.New("invalid Age secret key: malformed identity encoding")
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
	trimmedKey := strings.TrimSpace(trimUTF8BOMString(secretKey))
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
