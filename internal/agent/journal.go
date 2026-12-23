package agent

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"sync"

	"github.com/Wolverinoid/swarmpilot/internal/protocol"
)

const journalSize = 200

type entry struct {
	ID       string          `json:"id"`
	Status   protocol.Status `json:"status"`
	Reported bool            `json:"reported"`
}

// journal remembers command ids and results, never payloads.
type journal struct {
	mu      sync.Mutex
	path    string
	entries []entry
}

func openJournal(path string) (*journal, error) {
	j := &journal{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &j.entries); err != nil {
		return nil, err
	}
	// interrupted by a restart: forget, so the manager delivers them again
	j.entries = slices.DeleteFunc(j.entries, func(e entry) bool { return !protocol.Final(e.Status.State) })
	return j, nil
}

func (j *journal) get(id string) (entry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, e := range j.entries {
		if e.ID == id {
			return e, true
		}
	}
	return entry{}, false
}

func (j *journal) put(e entry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if i := slices.IndexFunc(j.entries, func(o entry) bool { return o.ID == e.ID }); i >= 0 {
		j.entries[i] = e
	} else {
		j.entries = append(j.entries, e)
	}
	j.entries = j.entries[max(0, len(j.entries)-journalSize):]
	data, err := json.Marshal(j.entries)
	if err != nil {
		return err
	}
	if err := os.WriteFile(j.path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(j.path+".tmp", j.path)
}

// pending lists commands that are running or whose result is not delivered.
func (j *journal) pending() []entry {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []entry
	for _, e := range j.entries {
		if !e.Reported {
			out = append(out, e)
		}
	}
	return out
}
