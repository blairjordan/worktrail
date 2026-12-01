package cli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	_ "modernc.org/sqlite"
)

type profile struct {
	Server    string
	Workspace string
	DataDir   string
}

type operation struct {
	ID        string          `json:"id"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

func privateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("create local state directory: %w", err)
	}
	return nil
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".worktrail-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	// Windows cannot flush a directory handle ("Access is denied"), and its
	// rename is already durable once it returns. Elsewhere, sync the directory
	// so the rename survives a crash.
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (p profile) tokenPath() string {
	key := sha256.Sum256([]byte(p.Server))
	return filepath.Join(p.DataDir, fmt.Sprintf("credentials-%x.json", key))
}

func (p profile) readToken() (token, error) {
	var t token
	data, err := os.ReadFile(p.tokenPath())
	if errors.Is(err, os.ErrNotExist) {
		return t, errors.New("sign in with worktrail login --device")
	}
	if err != nil {
		return t, fmt.Errorf("read credentials: %w", err)
	}
	if err := json.Unmarshal(data, &t); err != nil || t.AccessToken == "" || t.AgentID == "" {
		return token{}, errors.New("invalid credentials file, sign in again")
	}
	return t, nil
}

func (p profile) writeToken(t token) error {
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return writeAtomic(p.tokenPath(), data, 0600)
}

func (p profile) openDB(ctx context.Context) (*sql.DB, error) {
	if err := privateDir(p.DataDir); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(filepath.Join(p.DataDir, "outbox.sqlite"))
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	dsn := url.URL{
		Scheme: "file", Path: uriPath,
		RawQuery: "_txlock=immediate&_pragma=busy_timeout(15000)&_pragma=secure_delete(ON)",
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS outbox (
			position INTEGER PRIMARY KEY,
			server TEXT NOT NULL,
			agent TEXT NOT NULL,
			workspace TEXT NOT NULL,
			id TEXT NOT NULL,
			tool TEXT NOT NULL,
			arguments BLOB NOT NULL,
			error TEXT,
			UNIQUE(server, agent, workspace, id)
		);
		CREATE TABLE IF NOT EXISTS hook_brief (
			server TEXT NOT NULL,
			agent TEXT NOT NULL,
			workspace TEXT NOT NULL,
			harness TEXT NOT NULL,
			session TEXT NOT NULL,
			watermark INTEGER NOT NULL,
			PRIMARY KEY(server, agent, workspace, harness, session)
		);
	`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// withWrite locks the database across the read and update. A process that dies
// during a request leaves the operation available to replay with its original ID.
func withWrite(ctx context.Context, db *sql.DB, run func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (p profile) enqueue(ctx context.Context, db *sql.DB, agent string, op operation) error {
	return withWrite(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO outbox (server, agent, workspace, id, tool, arguments)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (server, agent, workspace, id) DO NOTHING`,
			p.Server, agent, p.Workspace, op.ID, op.Tool, []byte(op.Arguments))
		if err != nil {
			return err
		}
		var tool, failure string
		var arguments []byte
		err = tx.QueryRowContext(ctx, `
			SELECT tool, arguments, COALESCE(error, '') FROM outbox
			WHERE server = ? AND agent = ? AND workspace = ? AND id = ?`,
			p.Server, agent, p.Workspace, op.ID).Scan(&tool, &arguments, &failure)
		if err != nil {
			return err
		}
		if failure != "" {
			return fmt.Errorf("event %s was rejected: %s", op.ID, failure)
		}
		if tool != op.Tool || string(arguments) != string(op.Arguments) {
			return fmt.Errorf("event %s already exists locally with different arguments", op.ID)
		}
		return nil
	})
}
