package secretstore

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"fritz/internal/config"
	"fritz/internal/fsstore"
)

const CurrentVersion = 1

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,127}$`)

type Paths struct {
	Root string
	File string
}

type Entry struct {
	Name      string
	Value     string
	UpdatedAt string
}

type ListEntry struct {
	Name      string
	UpdatedAt string
}

type fileEntry struct {
	Value     string `json:"value"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type fileData struct {
	Version int                  `json:"version"`
	Secrets map[string]fileEntry `json:"secrets"`
}

type Store struct {
	path string
	now  func() time.Time
}

func ResolvePaths(cwd string) Paths {
	root := config.WorkspaceStateRoot(cwd)
	return Paths{
		Root: root,
		File: config.DefaultWorkspaceSecretsFile(cwd),
	}
}

func New(cwd string) *Store {
	return &Store{
		path: ResolvePaths(cwd).File,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

func ValidateName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	return nil
}

func (s *Store) Path() string {
	return s.path
}

func (s *Store) Set(name string, value string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if value == "" {
		return errors.New("secret value must not be empty")
	}
	return fsstore.UpdateJSON(s.path, newFileData(), func(data fileData, _ bool) (fileData, bool, error) {
		data = normalizeFileData(data)
		data.Secrets[name] = fileEntry{
			Value:     value,
			UpdatedAt: s.now().Format(time.RFC3339),
		}
		return data, true, nil
	})
}

func (s *Store) Get(name string) (Entry, bool, error) {
	if err := ValidateName(name); err != nil {
		return Entry{}, false, err
	}
	data, err := s.load()
	if err != nil {
		return Entry{}, false, err
	}
	entry, ok := data.Secrets[name]
	if !ok {
		return Entry{}, false, nil
	}
	return Entry{Name: name, Value: entry.Value, UpdatedAt: entry.UpdatedAt}, true, nil
}

func (s *Store) Delete(name string) (bool, error) {
	if err := ValidateName(name); err != nil {
		return false, err
	}
	var deleted bool
	err := fsstore.UpdateJSON(s.path, newFileData(), func(data fileData, _ bool) (fileData, bool, error) {
		data = normalizeFileData(data)
		if _, ok := data.Secrets[name]; !ok {
			return data, false, nil
		}
		delete(data.Secrets, name)
		deleted = true
		return data, true, nil
	})
	return deleted, err
}

func (s *Store) List() ([]ListEntry, error) {
	data, err := s.load()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(data.Secrets))
	for name := range data.Secrets {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ListEntry, 0, len(names))
	for _, name := range names {
		out = append(out, ListEntry{Name: name, UpdatedAt: data.Secrets[name].UpdatedAt})
	}
	return out, nil
}

func (s *Store) load() (fileData, error) {
	data, _, err := fsstore.ReadJSON(s.path, newFileData())
	if err != nil {
		return fileData{}, err
	}
	return normalizeFileData(data), nil
}

func newFileData() fileData {
	return fileData{
		Version: CurrentVersion,
		Secrets: map[string]fileEntry{},
	}
}

func normalizeFileData(data fileData) fileData {
	if data.Version == 0 {
		data.Version = CurrentVersion
	}
	if data.Secrets == nil {
		data.Secrets = map[string]fileEntry{}
	}
	return data
}
