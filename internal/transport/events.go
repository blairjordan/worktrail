package transport

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/blairjordan/worktrail/internal/state"
)

const (
	streamPageSize = 100
	streamPoll     = time.Second
	streamIdle     = 15 * time.Second
	streamWrite    = 5 * time.Second
)

type eventSubscriber interface {
	Subscribe(string) (<-chan struct{}, func())
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	workspace := r.URL.Query().Get("workspace")
	if workspace == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "workspace is required"})
		return
	}
	scope, _ := toolScope("events")
	agent, ok := s.authenticate(w, r, workspace, scope)
	if !ok {
		return
	}

	var cursor int64
	last := r.Header.Get("Last-Event-ID")
	if last == "" {
		last = r.URL.Query().Get("after")
	}
	if last != "" {
		value, err := strconv.ParseInt(last, 10, 64)
		if err != nil || value < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "event cursor must be a nonnegative integer"})
			return
		}
		cursor = value
	}

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		return
	}

	var changes <-chan struct{}
	if subscriber, ok := s.store.(eventSubscriber); ok {
		var unsubscribe func()
		changes, unsubscribe = subscriber.Subscribe(workspace)
		defer unsubscribe()
	}
	page, err := s.eventPage(r, workspace, agent, cursor)
	if err != nil {
		status, details := commandError(err)
		writeJSON(w, status, details)
		return
	}

	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	_ = controller.SetWriteDeadline(time.Now().Add(streamWrite))
	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil || !flushStream(controller) {
		return
	}

	ticker := time.NewTicker(streamPoll)
	defer ticker.Stop()
	lastOutput := time.Now()
	for {
		if r.Context().Err() != nil {
			return
		}
		if _, err := s.auth.Authenticate(r, workspace, scope); err != nil {
			return
		}
		if len(page.Events) > 0 {
			_ = controller.SetWriteDeadline(time.Now().Add(streamWrite))
			for _, event := range page.Events {
				if event.Seq <= cursor {
					return
				}
				data, err := json.Marshal(event)
				if err != nil {
					return
				}
				if _, err := fmt.Fprintf(w, "id: %d\nevent: workspace\ndata: %s\n\n", event.Seq, data); err != nil {
					return
				}
				cursor = event.Seq
			}
			if !flushStream(controller) {
				return
			}
			lastOutput = time.Now()
		}
		advanced := page.Watermark > cursor || len(page.Events) > 0
		if page.Watermark > cursor {
			cursor = page.Watermark
		}
		if !page.HasMore || !advanced {
			select {
			case <-r.Context().Done():
				return
			case _, open := <-changes:
				if !open {
					changes = nil
				}
			case <-ticker.C:
			}
			if time.Since(lastOutput) >= streamIdle {
				_ = controller.SetWriteDeadline(time.Now().Add(streamWrite))
				if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil || !flushStream(controller) {
					return
				}
				lastOutput = time.Now()
			}
		}

		page, err = s.eventPage(r, workspace, agent, cursor)
		if err != nil {
			return
		}
	}
}

// Keep a deadline only while writing. An expired HTTP/2 write deadline
// terminates the stream, even when it was idle while waiting for events.
func flushStream(controller *http.ResponseController) bool {
	if err := controller.Flush(); err != nil {
		return false
	}
	_ = controller.SetWriteDeadline(time.Time{})
	return true
}

func (s *server) eventPage(r *http.Request, workspace, agent string, cursor int64) (state.EventPage, error) {
	result, err := s.store.Call(r.Context(), workspace, agent, "events", map[string]any{"after": cursor, "limit": streamPageSize})
	if err != nil {
		return state.EventPage{}, err
	}
	page, ok := result.(state.EventPage)
	if !ok {
		return state.EventPage{}, fmt.Errorf("unexpected events response %T", result)
	}
	return page, nil
}
