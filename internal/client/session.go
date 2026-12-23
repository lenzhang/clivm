package client

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"clivm/internal/protocol"
)

const sessionFile = ".clivm/current_session"

func validateSession(id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\") || strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("invalid session ID %q", id)
	}
	return nil
}

func ResolveSession(explicit string) (string, error) {
	id := explicit
	if id == "" {
		id = os.Getenv(protocol.EnvSessionID)
	}
	if id == "" {
		b, err := os.ReadFile(sessionFile)
		if errors.Is(err, os.ErrNotExist) {
			return "", errors.New("no session: run clivm up, pass a session ID or name (clivm ps lists them), or set CLIVM_SESSION")
		}
		if err != nil {
			return "", err
		}
		id = strings.TrimSpace(string(b))
	}
	return id, validateSession(id)
}

func SaveSession(id string) error {
	if err := validateSession(id); err != nil {
		return err
	}
	if err := os.MkdirAll(".clivm", 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(".clivm", "session-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(id + "\n")
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), sessionFile)
}

// ClearSession leaves the directory without a default session.
func ClearSession() error {
	if err := os.Remove(sessionFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func ForgetSession(id string) error {
	b, err := os.ReadFile(sessionFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(b)) == id {
		return os.Remove(sessionFile)
	}
	return nil
}
