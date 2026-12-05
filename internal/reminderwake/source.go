package reminderwake

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"fritz/internal/fsstore"
	"fritz/internal/heartbeat"
	"fritz/internal/logx"
	"fritz/internal/reminder"
)

type Source struct {
	reminderPath   string
	sessionMapPath string
	channel        string
}

type sessionMapFile struct {
	Version  int               `json:"version"`
	Sessions map[string]string `json:"sessions"`
}

func New(reminderPath string, sessionMapPath string) *Source {
	return &Source{
		reminderPath:   reminderPath,
		sessionMapPath: sessionMapPath,
	}
}

func NewForChannel(reminderPath string, sessionMapPath string, channel string) *Source {
	return &Source{
		reminderPath:   reminderPath,
		sessionMapPath: sessionMapPath,
		channel:        strings.TrimSpace(channel),
	}
}

func (s *Source) WithChannel(channel string) *Source {
	s.channel = strings.TrimSpace(channel)
	return s
}

func (s *Source) Due(ctx context.Context, now time.Time) ([]heartbeat.Wake, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	channel := strings.TrimSpace(s.channel)
	if channel == "" {
		channel = heartbeat.ChannelFromContext(ctx)
	}

	state, exists, err := readJSONFile(s.sessionMapPath, sessionMapFile{})
	if err != nil {
		return nil, err
	}
	if !exists || len(state.Sessions) == 0 {
		return nil, nil
	}

	keys := make([]string, 0, len(state.Sessions))
	for key := range state.Sessions {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	byPath := make(map[string]string, len(state.Sessions)*2)
	for _, key := range keys {
		path := strings.TrimSpace(state.Sessions[key])
		if path == "" {
			continue
		}
		byPath[path] = key
		byPath[filepath.Clean(path)] = key
	}
	if len(byPath) == 0 {
		return nil, nil
	}

	var wakes []heartbeat.Wake
	nowUTC := now.UTC()
	stamp := nowUTC.Format(time.RFC3339Nano)

	err = fsstore.UpdateJSON(s.reminderPath, reminder.File{}, func(file reminder.File, fileExists bool) (reminder.File, bool, error) {
		if !fileExists || len(file.Reminders) == 0 {
			return file, false, nil
		}
		if file.Version == 0 {
			file.Version = reminder.CurrentVersion
		}
		changed := false
		for i := range file.Reminders {
			item := &file.Reminders[i]
			if strings.TrimSpace(item.TriggeredAt) != "" {
				continue
			}
			when, parseErr := time.Parse(time.RFC3339Nano, item.When)
			if parseErr != nil {
				continue
			}
			if when.After(nowUTC) {
				continue
			}

			rawPath := strings.TrimSpace(item.SessionPath)
			key := byPath[rawPath]
			if key == "" && rawPath != "" {
				key = byPath[filepath.Clean(rawPath)]
			}
			if key == "" {
				continue
			}
			wake, ok := wakeFromSessionKey(key)
			if !ok {
				logger := logx.Component("reminderwake")
				logger.Warn().
					Str("event", "reminderwake.key.invalid").
					Str("session_key", key).
					Str("reminder_id", item.ID).
					Msg("")
				continue
			}
			if channel != "" && !strings.EqualFold(wake.Channel, channel) {
				continue
			}

			item.TriggeredAt = stamp
			changed = true
			wake.Reason = fmt.Sprintf("Reminder due at %s:\n%s", item.When, item.Text)
			wakes = append(wakes, wake)
		}
		return file, changed, nil
	})
	if err != nil {
		return nil, err
	}
	return wakes, nil
}

func wakeFromSessionKey(key string) (heartbeat.Wake, bool) {
	key = strings.TrimSpace(key)
	parts := strings.Split(key, ":")
	switch len(parts) {
	case 3:
		channel := strings.TrimSpace(parts[0])
		kind := strings.TrimSpace(parts[1])
		target := strings.TrimSpace(parts[2])
		if channel == "" || kind == "" || target == "" {
			return heartbeat.Wake{}, false
		}
		wake := heartbeat.Wake{
			TargetKey: key,
			Channel:   channel,
		}
		switch kind {
		case "dm":
			wake.ChatID = target
			wake.UserID = target
		case "group":
			wake.ChatID = target
		default:
			wake.ChatID = target
		}
		return wake, true
	case 5:
		channel := strings.TrimSpace(parts[0])
		kind := strings.TrimSpace(parts[1])
		channelID := strings.TrimSpace(parts[3])
		threadTS := strings.TrimSpace(parts[4])
		if channel != "slack" || kind == "" || channelID == "" {
			return heartbeat.Wake{}, false
		}
		wake := heartbeat.Wake{
			TargetKey: key,
			Channel:   channel,
			ChatID:    channelID,
		}
		if threadTS != "" && threadTS != channelID {
			wake.ThreadTS = threadTS
		}
		return wake, true
	default:
		return heartbeat.Wake{}, false
	}
}
