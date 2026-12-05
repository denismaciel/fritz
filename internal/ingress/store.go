package ingress

import "fritz/internal/fsstore"

func ReadJSONFile[T any](path string, fallback T) (T, bool, error) {
	return fsstore.ReadJSON(path, fallback)
}

func WriteJSONFileAtomic(path string, value any) error {
	return fsstore.WithLock(path, func() error {
		return fsstore.WriteJSONAtomic(path, value)
	})
}

func UpdateJSONFile[T any](path string, fallback T, fn func(current T, exists bool) (next T, write bool, err error)) error {
	return fsstore.UpdateJSON(path, fallback, fn)
}

type MetaFile struct {
	Version   int    `json:"version"`
	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type SessionMapFile struct {
	Version  int               `json:"version"`
	Sessions map[string]string `json:"sessions"`
}

type BindingsFile struct {
	Version  int      `json:"version"`
	Bindings []string `json:"bindings"`
}

type TelegramOffsetFile struct {
	Version    int   `json:"version"`
	NextOffset int64 `json:"nextOffset"`
}

type TelegramAllowlistFile struct {
	Version int      `json:"version"`
	Users   []string `json:"users"`
}

type TelegramPairingRecord struct {
	UserID   string `json:"userId"`
	ChatID   string `json:"chatId,omitempty"`
	PairedAt string `json:"pairedAt"`
}

type TelegramPairingFile struct {
	Version int                     `json:"version"`
	Paired  []TelegramPairingRecord `json:"paired"`
}

type SlackAllowlistFile struct {
	Version  int      `json:"version"`
	Users    []string `json:"users,omitempty"`
	Channels []string `json:"channels,omitempty"`
}

type SlackEventStateFile struct {
	Version      int      `json:"version"`
	RecentEvents []string `json:"recentEvents,omitempty"`
}

type SlackContextBinding struct {
	RouteKey  string            `json:"routeKey"`
	TeamID    string            `json:"teamId,omitempty"`
	ChannelID string            `json:"channelId,omitempty"`
	ThreadTS  string            `json:"threadTs,omitempty"`
	Title     string            `json:"title,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	UpdatedAt string            `json:"updatedAt,omitempty"`
}

type SlackContextStateFile struct {
	Version  int                   `json:"version"`
	Bindings []SlackContextBinding `json:"bindings,omitempty"`
}
