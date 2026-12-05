package reminderwake

import "fritz/internal/fsstore"

func readJSONFile[T any](path string, fallback T) (T, bool, error) {
	return fsstore.ReadJSON(path, fallback)
}
