package updater

import (
	"errors"
	"os"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
)

// The installer-owned supervisor may be older than the running Agent. It
// rewrites the current receipt, dropping unknown fields, and knows nothing
// about earlier tasks. Keep identity bindings outside its transaction file.
const historyName = ".agent-update-history.json"
const historyLimit = 128

type updateHistory map[string]receipt

func (r receipt) active() bool {
	return r.Phase == "pending" || r.Phase == "trial" || r.Phase == "restoring"
}

func (r receipt) sameIntent(other receipt) bool {
	return r.Task == other.Task && r.Node == other.Node && r.Target == other.Target &&
		r.Deadline.Equal(other.Deadline) && sameDelivery(r.Delivery, other.Delivery) &&
		(r.Attempt == 0 || other.Attempt == 0 || r.Attempt == other.Attempt) &&
		(r.KeySHA256 == "" || other.KeySHA256 == "" || r.KeySHA256 == other.KeySHA256)
}

func readUpdateHistory(dir string, current *receipt) (updateHistory, error) {
	var history updateHistory
	err := state.ReadUpdateFile(dir, historyName, &history)
	if errors.Is(err, os.ErrNotExist) {
		history = make(updateHistory)
	} else if err != nil {
		return nil, err
	}
	if history == nil || len(history) > historyLimit {
		return nil, errors.New("invalid update history")
	}
	for task, old := range history {
		if task != old.Task || old.validate() != nil {
			return nil, errors.New("invalid update history entry")
		}
	}
	if current.Task != "" {
		if old, ok := history[current.Task]; ok {
			if !old.sameIntent(*current) {
				return nil, errors.New("update journal does not match history")
			}
			if current.KeySHA256 == "" {
				current.KeySHA256 = old.KeySHA256
			}
			if current.Attempt == 0 {
				current.Attempt = old.Attempt
			}
		}
		// Only the supervisor decides the outcome of an installation.
		history[current.Task] = *current
	}
	return history, nil
}

func (h updateHistory) save(dir string) error {
	now := time.Now()
	// The Panel can request a late receipt even after the 24-hour
	// reconciliation window, so retain terminal entries until capacity.
	// Never evict a request that could still trigger an installation.
	for len(h) > historyLimit {
		var oldest string
		for task, r := range h {
			if !r.Deadline.After(now) && (oldest == "" || r.Deadline.Before(h[oldest].Deadline)) {
				oldest = task
			}
		}
		if oldest == "" {
			return errors.New("update history full")
		}
		delete(h, oldest)
	}
	return state.WriteFile(dir, historyName, h)
}
