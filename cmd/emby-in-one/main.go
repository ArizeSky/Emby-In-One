package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"emby-in-one/internal/backend"
)

// Version is set at build time via -ldflags "-X main.Version=..."
var Version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--version" {
		_, _ = fmt.Fprintln(stdout, Version)
		return 0
	}
	if len(args) > 0 && args[0] == "--reset-password" {
		return runResetPassword(args[1:], stdout, stderr)
	}

	if len(args) > 0 && args[0] == "--restore" {
		return runRestore(args[1:], os.Stdin, stdout, stderr)
	}

	startPprof(stderr)
	app, err := backend.StartApp()
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error()+"\n")
		return 1
	}
	app.Version = Version
	runErr := app.Run()
	// Close explicitly instead of deferring it: a failed close (e.g. the SQLite
	// handle could not be released) is then reported to the caller and makes the
	// process exit non-zero, matching the "no fake success" rule.
	closeErr := app.Close()
	if runErr != nil {
		_, _ = io.WriteString(stderr, runErr.Error()+"\n")
		return 1
	}
	if closeErr != nil {
		_, _ = io.WriteString(stderr, "close: "+closeErr.Error()+"\n")
	}
	// A close error is reported above but does not cancel a restart: exec releases
	// every handle the failed close left open, and exiting here would leave an
	// unsupervised instance down.
	if app.RestartRequested() {
		// Returns only on failure. The non-zero exit then lets a supervisor try.
		_, _ = io.WriteString(stderr, "restart: "+backend.RestartProcess().Error()+"\n")
		return 1
	}
	if closeErr != nil {
		return 1
	}
	return 0
}

// runRestore prepares a backup file; the next start of the service applies it.
// The password of an encrypted backup is read from stdin, which keeps it out of
// the process list and the shell history.
func runRestore(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		_, _ = io.WriteString(stderr, "usage: emby-in-one --restore <backup-file>\n")
		return 1
	}
	createdAt, err := backend.ScheduleRestore(args[0], func() (string, error) {
		_, _ = io.WriteString(stderr, "Backup password: ")
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			return "", fmt.Errorf("read backup password from stdin: %w", err)
		}
		return strings.TrimRight(line, "\r\n"), nil
	})
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error()+"\n")
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Backup from %s is ready. Restart the service to apply it.\n", createdAt.Local().Format(time.RFC3339))
	return 0
}

const resetPasswordUsage = "usage: emby-in-one --reset-password <new-password|-> [--force]\n"

// runResetPassword parses the reset command. A password of "-" is read from stdin, which
// keeps it out of the process list and out of the shell history.
func runResetPassword(args []string, stdout, stderr io.Writer) int {
	password := ""
	force := false
	for _, arg := range args {
		switch arg {
		case "--force":
			force = true
		case "-":
			password = "-"
		default:
			if password != "" {
				_, _ = io.WriteString(stderr, resetPasswordUsage)
				return 1
			}
			password = arg
		}
	}
	if password == "" {
		_, _ = io.WriteString(stderr, resetPasswordUsage)
		return 1
	}
	if password == "-" {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			_, _ = io.WriteString(stderr, "read password from stdin: "+err.Error()+"\n")
			return 1
		}
		password = strings.TrimRight(string(raw), "\r\n")
	}
	if err := resetPassword(password, force, stdout); err != nil {
		_, _ = io.WriteString(stderr, err.Error()+"\n")
		return 1
	}
	return 0
}

// ensureServiceStopped refuses to touch the token file while a server instance is running.
// A live instance holds the tokens in memory and writes the whole file back on its next
// login or logout, which would restore every token this command just cleared. The probe
// asks the configured port; anything that answers means the operator should stop the
// service first.
func ensureServiceStopped(cfg backend.Config, force bool) error {
	if force {
		return nil
	}
	address := "127.0.0.1:" + strconv.Itoa(cfg.Server.Port)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + address + "/System/Info/Public")
	if err != nil {
		return nil // nothing listening on the configured port
	}
	_ = resp.Body.Close()
	return fmt.Errorf("emby-in-one is still running on %s; stop it first (systemctl stop emby-in-one) or pass --force", address)
}

func resetPassword(newPassword string, force bool, stdout io.Writer) error {
	if strings.TrimSpace(newPassword) == "" {
		return fmt.Errorf("new password cannot be empty")
	}
	store, err := backend.LoadConfigStore()
	if err != nil {
		return err
	}
	if err := ensureServiceStopped(store.Snapshot(), force); err != nil {
		return err
	}
	hashed, err := backend.HashPassword(newPassword)
	if err != nil {
		return err
	}
	if err := store.Mutate(func(cfg *backend.Config) error {
		cfg.Admin.Password = hashed
		return nil
	}); err != nil {
		return err
	}
	if err := store.Save(); err != nil {
		return err
	}

	// Clear all proxy tokens but preserve _proxyUserId. The write is atomic: a truncated
	// tokens.json makes AuthManager.load fail and the service refuse to start.
	tokenFile := filepath.Join(store.Snapshot().DataDir, "tokens.json")
	if _, err := os.Stat(tokenFile); err == nil {
		raw, readErr := os.ReadFile(tokenFile)
		minimal := []byte("{}\n")
		if readErr == nil {
			var parsed map[string]any
			if jsonErr := json.Unmarshal(raw, &parsed); jsonErr == nil {
				if proxyID, ok := parsed["_proxyUserId"]; ok {
					if out, marshalErr := json.MarshalIndent(map[string]any{"_proxyUserId": proxyID}, "", "  "); marshalErr == nil {
						minimal = out
					}
				}
			}
		}
		if err := backend.WriteFileAtomic(tokenFile, minimal, backend.PrivateFileMode()); err != nil {
			return fmt.Errorf("clear proxy tokens: %w", err)
		}
	}

	_, _ = io.WriteString(stdout, "Administrator password reset successfully.\n")
	return nil
}
