package cmd

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/spf13/cobra"
)

// Keep the secret and digest on separate streams. The caller must protect stdout.
func newTokenCommand() *cobra.Command {
	return &cobra.Command{Use: "generate-token", Short: "Write a random token to stdout and its SHA-256 digest to stderr", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var b [32]byte
			rand.Read(b[:])
			token := hex.EncodeToString(b[:])
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), token); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.ErrOrStderr(), "%x\n", sha256.Sum256([]byte(token)))
			return err
		}}
}
