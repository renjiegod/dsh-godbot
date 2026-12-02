// Command signtool makes publisher keys and signs a release's SHA256SUMS for the updater.
//
//	go run ./internal/update/signtool keygen PRIVATE_KEY_FILE   # prints the public key (base64)
//	go run ./internal/update/signtool sign PRIVATE_KEY_FILE SHA256SUMS > SHA256SUMS.sig
//	go run ./internal/update/signtool public PRIVATE_KEY_FILE
//
// The private key file holds the base64 ed25519 seed and is created with mode 0600.
// Keep the release key on the release machine; never commit it.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "signtool:", err)
		os.Exit(2)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: signtool keygen|public KEY | signtool sign KEY FILE")
	}
	switch args[0] {
	case "keygen":
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return err
		}
		f, err := os.OpenFile(args[1], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(base64.StdEncoding.EncodeToString(seed) + "\n"); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		fmt.Println(base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)))
		return nil
	case "public", "sign":
		raw, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return errors.New("the key file is not a base64 ed25519 seed")
		}
		key := ed25519.NewKeyFromSeed(seed)
		if args[0] == "public" {
			fmt.Println(base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
			return nil
		}
		if len(args) != 3 {
			return errors.New("usage: signtool sign KEY FILE")
		}
		data, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		fmt.Println(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)))
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}
