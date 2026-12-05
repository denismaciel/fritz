package ingress

import "time"

func EnsureLayout(paths StatePaths, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	timestamp := now.UTC().Format(time.RFC3339Nano)
	if err := UpdateJSONFile(paths.MetaPath, MetaFile{}, func(meta MetaFile, _ bool) (MetaFile, bool, error) {
		if meta.Version == 0 {
			meta.Version = CurrentStoreVersion
			meta.CreatedAt = timestamp
		}
		meta.UpdatedAt = timestamp
		return meta, true, nil
	}); err != nil {
		return err
	}
	return UpdateJSONFile(paths.BindingsCurrentPath, BindingsFile{}, func(bindings BindingsFile, exists bool) (BindingsFile, bool, error) {
		if !exists {
			return BindingsFile{Version: CurrentStoreVersion, Bindings: []string{}}, true, nil
		}
		if bindings.Version == 0 {
			bindings.Version = CurrentStoreVersion
			if bindings.Bindings == nil {
				bindings.Bindings = []string{}
			}
			return bindings, true, nil
		}
		return bindings, false, nil
	})
}
