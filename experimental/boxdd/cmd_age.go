package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/sagernet/sing-box/experimental/libbox"
	E "github.com/sagernet/sing/common/exceptions"

	"github.com/spf13/cobra"
)

const maxAgeDecryptStdinBytes = 32 * 1024 * 1024

type ageDecryptRequest struct {
	SecretKey  string `json:"secret_key"`
	DataBase64 string `json:"data_base64"`
}

var commandDecryptAge = &cobra.Command{
	Use:          "decrypt-age",
	Short:        "Decrypt an age-encrypted payload read from stdin",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	Run: func(command *cobra.Command, args []string) {
		err := runDecryptAge(os.Stdin, os.Stdout)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(1)
		}
	},
}

func init() {
	mainCommand.AddCommand(commandDecryptAge)
}

func runDecryptAge(stdin io.Reader, stdout io.Writer) error {
	rawInput, err := io.ReadAll(io.LimitReader(stdin, maxAgeDecryptStdinBytes+1))
	if err != nil {
		return E.Cause(err, "read decrypt-age input")
	}
	if len(rawInput) > maxAgeDecryptStdinBytes {
		return E.New("decrypt-age input exceeds ", maxAgeDecryptStdinBytes, " bytes")
	}
	var request ageDecryptRequest
	err = json.Unmarshal(rawInput, &request)
	if err != nil {
		return E.Cause(err, "decode decrypt-age input")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(request.DataBase64)
	if err != nil {
		return E.Cause(err, "decode base64 ciphertext")
	}
	plaintext, err := libbox.DecryptAge(ciphertext, request.SecretKey)
	if err != nil {
		return err
	}
	_, err = stdout.Write(plaintext)
	return err
}
