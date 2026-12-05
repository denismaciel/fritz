package reminder

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"fritz/internal/config"
	"fritz/internal/fsstore"
)

const CurrentVersion = 1

type Reminder struct {
	ID          string `json:"id"`
	SessionPath string `json:"sessionPath"`
	When        string `json:"when"`
	Text        string `json:"text"`
	CreatedAt   string `json:"createdAt"`
	TriggeredAt string `json:"triggeredAt,omitempty"`
}

type File struct {
	Version   int        `json:"version"`
	Reminders []Reminder `json:"reminders"`
}

type ReminderInput struct {
	SessionPath string
	When        time.Time
	Text        string
}

type Store struct {
	path string
}

func NewStore(cwd string) *Store {
	return &Store{path: filepath.Join(config.DefaultWorkspaceGatewayRoot(cwd), "reminders", "reminders.json")}
}

func NewStoreAt(path string) *Store {
	return &Store{path: path}
}

func NewStoreAtPath(path string) *Store {
	return &Store{path: path}
}

func (s *Store) Load() (File, error) {
	state, _, err := fsstore.ReadJSON(s.path, File{})
	if err != nil {
		return File{}, err
	}
	return normalizeFile(state), nil
}

func (s *Store) Save(state File) error {
	state = normalizeFile(state)
	return fsstore.WithLock(s.path, func() error {
		return fsstore.WriteJSONAtomic(s.path, state)
	})
}

func (s *Store) Set(now time.Time, input ReminderInput) (Reminder, error) {
	if strings.TrimSpace(input.SessionPath) == "" {
		return Reminder{}, fmt.Errorf("reminder requires current session")
	}
	if strings.TrimSpace(input.Text) == "" {
		return Reminder{}, fmt.Errorf("reminder text missing")
	}
	if input.When.IsZero() {
		return Reminder{}, fmt.Errorf("reminder time missing")
	}
	var item Reminder
	err := fsstore.UpdateJSON(s.path, File{}, func(state File, _ bool) (File, bool, error) {
		state = normalizeFile(state)
		item = Reminder{
			ID:          newID(),
			SessionPath: strings.TrimSpace(input.SessionPath),
			When:        input.When.UTC().Format(time.RFC3339Nano),
			Text:        strings.TrimSpace(input.Text),
			CreatedAt:   now.UTC().Format(time.RFC3339Nano),
		}
		state.Reminders = append(state.Reminders, item)
		sort.Slice(state.Reminders, func(i, j int) bool { return state.Reminders[i].When < state.Reminders[j].When })
		return state, true, nil
	})
	if err != nil {
		return Reminder{}, err
	}
	return item, nil
}

func (s *Store) List() ([]Reminder, error) {
	state, err := s.Load()
	if err != nil {
		return nil, err
	}
	out := append([]Reminder(nil), state.Reminders...)
	sort.Slice(out, func(i, j int) bool { return out[i].When < out[j].When })
	return out, nil
}

func (s *Store) Delete(id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	var deleted bool
	err := fsstore.UpdateJSON(s.path, File{}, func(state File, _ bool) (File, bool, error) {
		state = normalizeFile(state)
		filtered := state.Reminders[:0]
		for _, item := range state.Reminders {
			if item.ID == id {
				deleted = true
				continue
			}
			filtered = append(filtered, item)
		}
		state.Reminders = filtered
		if !deleted {
			return state, false, nil
		}
		return state, true, nil
	})
	return deleted, err
}

func (s *Store) ClaimDue(now time.Time) ([]Reminder, error) {
	var due []Reminder
	err := fsstore.UpdateJSON(s.path, File{}, func(state File, _ bool) (File, bool, error) {
		state = normalizeFile(state)
		changed := false
		for i := range state.Reminders {
			item := &state.Reminders[i]
			if strings.TrimSpace(item.TriggeredAt) != "" {
				continue
			}
			when, err := time.Parse(time.RFC3339Nano, item.When)
			if err != nil {
				continue
			}
			if when.After(now.UTC()) {
				continue
			}
			item.TriggeredAt = now.UTC().Format(time.RFC3339Nano)
			due = append(due, *item)
			changed = true
		}
		return state, changed, nil
	})
	if err != nil {
		return nil, err
	}
	return due, nil
}

func normalizeFile(state File) File {
	if state.Version == 0 {
		state.Version = CurrentVersion
	}
	if state.Reminders == nil {
		state.Reminders = []Reminder{}
	}
	return state
}
