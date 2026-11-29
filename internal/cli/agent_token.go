package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/velixio/paymux/internal/config"
	"github.com/velixio/paymux/internal/dashboard"
	"github.com/velixio/paymux/internal/migrations"
	"github.com/velixio/paymux/internal/store"
)

const agentTokenUsage = "usage: paymux agent-token create --email <user email> --name <name> --scopes read[,payments] --out <file> [--mode live|test] [--days 1-30] [--force]\n" +
	"       paymux agent-token list\n" +
	"       paymux agent-token revoke --id <agt_...>"

// runAgentToken handles "paymux agent-token ...": tokens for a local agent
// such as paymux-mcp. The token is written to --out (mode 0600) and never
// printed, so it does not end up in a terminal scrollback or a shell log.
func runAgentToken(ctx context.Context, args []string, env func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "create" && args[0] != "list" && args[0] != "revoke") {
		fmt.Fprintln(stderr, agentTokenUsage)
		return 2
	}
	cmd := args[0]
	fs := flag.NewFlagSet("agent-token "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	email := fs.String("email", "", "the dashboard user the token acts as")
	name := fs.String("name", "", "a name for the token, such as the machine it lives on")
	scopes := fs.String("scopes", dashboard.AgentScopeRead, "read, or read,payments to also approve, reject and sync")
	mode := fs.String("mode", "live", "live or test")
	days := fs.Int("days", 30, "lifetime in days, 1 to 30")
	out := fs.String("out", "", "file to write the token to (mode 0600)")
	force := fs.Bool("force", false, "replace --out if it exists")
	id := fs.String("id", "", "token id")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, agentTokenUsage)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "paymux agent-token %s: %v\n", cmd, err)
		return 1
	}
	if cmd == "create" && strings.TrimSpace(*out) == "" {
		return fail(errors.New("--out is required: the token is written to a file, never printed"))
	}
	if cmd == "revoke" && *id == "" {
		return fail(errors.New("--id is required"))
	}

	cfg, err := config.Load(env)
	if err != nil {
		return fail(err)
	}
	db, err := store.Open(ctx, cfg.DatabaseURL, cfg.DataDir, slog.New(slog.NewTextHandler(stderr, nil)))
	if err != nil {
		return fail(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx, migrations.FS); err != nil {
		return fail(err)
	}
	tokens := dashboard.AgentTokens{DB: db}

	switch cmd {
	case "list":
		rows, err := tokens.List(ctx)
		if err != nil {
			return fail(err)
		}
		now := time.Now()
		for _, t := range rows {
			state := "active"
			switch {
			case !t.RevokedAt.IsZero():
				state = "revoked"
			case !now.Before(t.ExpiresAt):
				state = "expired"
			}
			used := "never"
			if !t.LastUsedAt.IsZero() {
				used = t.LastUsedAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\t%s\texpires %s\tlast used %s\n", t.ID, state, t.Name, t.UserID, t.Mode,
				strings.Join(t.Scopes, ","), t.ExpiresAt.UTC().Format(time.RFC3339), used)
		}
		return 0
	case "revoke":
		ok, err := tokens.Revoke(ctx, *id)
		if err != nil {
			return fail(err)
		}
		if !ok {
			return fail(fmt.Errorf("no active token %s", *id))
		}
		fmt.Fprintf(stdout, "revoked %s\n", *id)
		return 0
	}

	path := *out
	if err := checkTokenTarget(path, *force); err != nil {
		return fail(err)
	}
	row, token, err := tokens.Create(ctx, dashboard.AgentTokenInput{Email: *email, Name: *name, Mode: *mode,
		Scopes: strings.Split(*scopes, ","), Days: *days})
	if errors.Is(err, dashboard.ErrInvalid) {
		return fail(errors.New(strings.TrimPrefix(err.Error(), dashboard.ErrInvalid.Error()+": ")))
	}
	if err != nil {
		return fail(err)
	}
	if err := writeTokenFile(path, token, *force); err != nil {
		if _, rerr := tokens.Revoke(ctx, row.ID); rerr != nil {
			fmt.Fprintf(stderr, "paymux agent-token create: also failed to revoke %s: %v\n", row.ID, rerr)
		}
		return fail(err)
	}
	fmt.Fprintf(stdout, "created %s (%s, %s, scopes %s), expires %s\nThe token is in %s (mode 0600); it is shown nowhere else.\n",
		row.ID, row.Name, row.Mode, strings.Join(row.Scopes, ","), row.ExpiresAt.UTC().Format(time.RFC3339), path)
	return 0
}

// checkTokenTarget refuses an existing file unless force, before a token is
// minted for nothing.
func checkTokenTarget(path string, force bool) error {
	if dir, err := os.Stat(filepath.Dir(path)); err == nil && dir.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by other users; put the token in a private directory", filepath.Dir(path))
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s exists and is not a regular file", path)
	}
	if !force {
		return fmt.Errorf("%s exists; pass --force to replace it", path)
	}
	return nil
}

// writeTokenFile writes the token with mode 0600, in a directory created 0700
// when missing and refused when other users may write to it (they could swap
// the file). It writes a new file and links it into place, so no other user
// can open it between create and chmod, and without --force an existing file
// is never replaced, even one created meanwhile.
func writeTokenFile(path, token string, force bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by other users; put the token in a private directory", dir)
	}
	if err := checkTokenTarget(path, force); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".agent-token-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(token + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if force {
		return os.Rename(tmp.Name(), path)
	}
	if err := os.Link(tmp.Name(), path); errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s exists; pass --force to replace it", path)
	} else if err != nil {
		return err
	}
	return nil
}
