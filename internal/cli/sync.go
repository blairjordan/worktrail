package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

type delivery struct {
	id       string
	response json.RawMessage
	rejected *requestError
}

type syncResult struct {
	Delivered int `json:"delivered"`
	Rejected  int `json:"rejected"`
	target    json.RawMessage
	targetErr error
}

func (c *client) sendNext(ctx context.Context, t token) (delivery, error) {
	var next delivery
	err := withWrite(ctx, c.db, func(tx *sql.Tx) error {
		var tool string
		var arguments []byte
		var position int64
		err := tx.QueryRowContext(ctx, `
			SELECT position, id, tool, arguments FROM outbox
			WHERE server = ? AND agent = ? AND workspace = ? AND error IS NULL
			ORDER BY position LIMIT 1`,
			c.Server, t.AgentID, c.Workspace).Scan(&position, &next.id, &tool, &arguments)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		next.response, err = c.invoke(ctx, t.AccessToken, tool, arguments)
		if err != nil {
			var remote *requestError
			if !errors.As(err, &remote) || remote.retryable() {
				return err
			}
			next.rejected = remote
			_, err = tx.ExecContext(ctx, `UPDATE outbox SET error = ?, arguments = X'' WHERE position = ?`, remote.Error(), position)
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM outbox WHERE position = ?`, position)
		return err
	})
	return next, err
}

// Each request is ordered with other CLI processes sharing this local outbox.
// Server-side deduplication handles a crash after commit before local deletion.
func (c *client) sync(ctx context.Context, t token, target string, stderr io.Writer) (syncResult, error) {
	var result syncResult
	refreshed := false
	for {
		next, err := c.sendNext(ctx, t)
		if isStatus(err, http.StatusUnauthorized) && !refreshed {
			t, err = c.refresh(ctx, t)
			if err == nil {
				refreshed = true
				continue
			}
		}
		if err != nil {
			return result, err
		}
		if next.id == "" {
			return result, nil
		}
		if next.rejected != nil {
			result.Rejected++
			if next.id == target {
				result.targetErr = next.rejected
			} else {
				fmt.Fprintf(stderr, "Queued event %s was rejected: %v\n", next.id, next.rejected)
			}
			continue
		}
		result.Delivered++
		if next.id == target {
			result.target = next.response
		}
	}
}

func (c *client) submit(ctx context.Context, t token, op operation, out, stderr io.Writer) error {
	if err := c.enqueue(ctx, c.db, t.AgentID, op); err != nil {
		return err
	}
	result, syncErr := c.sync(ctx, t, op.ID, stderr)
	if result.targetErr != nil {
		var remote *requestError
		if errors.As(result.targetErr, &remote) && len(remote.current) != 0 {
			if err := printJSON(out, remote.current); err != nil {
				return err
			}
		}
		return result.targetErr
	}
	if len(result.target) != 0 {
		return printJSON(out, result.target)
	}
	var failure sql.NullString
	err := c.db.QueryRowContext(context.WithoutCancel(ctx), `
		SELECT error FROM outbox WHERE server = ? AND agent = ? AND workspace = ? AND id = ?`,
		c.Server, t.AgentID, c.Workspace, op.ID).Scan(&failure)
	if errors.Is(err, sql.ErrNoRows) {
		// Another local process delivered the event after enqueue.
		return printJSON(out, map[string]string{"id": op.ID, "status": "delivered"})
	}
	if err != nil {
		return err
	}
	if failure.Valid {
		return fmt.Errorf("event %s was rejected: %s", op.ID, failure.String)
	}
	if syncErr != nil {
		fmt.Fprintf(stderr, "Event %s is pending: %v\n", op.ID, syncErr)
	}
	return printJSON(out, map[string]string{"id": op.ID, "status": "queued"})
}

func (c *client) listOutbox(ctx context.Context, t token, out io.Writer) error {
	rows, err := c.db.QueryContext(ctx, `
		SELECT id, tool, COALESCE(error, '') FROM outbox
		WHERE server = ? AND agent = ? AND workspace = ?
		ORDER BY position`, c.Server, t.AgentID, c.Workspace)
	if err != nil {
		return err
	}
	defer rows.Close()
	type entry struct {
		ID     string `json:"id"`
		Tool   string `json:"tool"`
		Status string `json:"status"`
		Error  string `json:"error,omitempty"`
	}
	entries := make([]entry, 0)
	for rows.Next() {
		current := entry{Status: "pending"}
		if err := rows.Scan(&current.ID, &current.Tool, &current.Error); err != nil {
			return err
		}
		if current.Error != "" {
			current.Status = "rejected"
		}
		entries = append(entries, current)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return printJSON(out, entries)
}
