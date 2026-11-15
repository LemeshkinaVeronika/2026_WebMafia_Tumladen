package service

import (
	"encoding/json"

	"github.com/webmafia/tumladan/internal/model"
)

// A patch replaces only the supplied settings keys. Arrays are whole values;
// omission keeps the latest persisted value, while explicit null is invalid.
func mergeRoomSettings(current model.JSONB, patch json.RawMessage) (json.RawMessage, error) {
	settings := make(map[string]json.RawMessage)
	if len(current) > 0 {
		if err := json.Unmarshal(current, &settings); err != nil {
			return nil, ErrInvalidRoomSettings
		}
		if settings == nil {
			settings = make(map[string]json.RawMessage)
		}
	}
	if len(patch) > 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(patch, &fields); err != nil || fields == nil {
			return nil, ErrInvalidRoomSettings
		}
		for key, raw := range fields {
			var value any
			if err := json.Unmarshal(raw, &value); err != nil || containsNull(value) {
				return nil, ErrInvalidRoomSettings
			}
			settings[key] = raw
		}
	}
	merged, err := json.Marshal(settings)
	if err != nil {
		return nil, ErrInvalidRoomSettings
	}
	return merged, nil
}

func containsNull(value any) bool {
	switch value := value.(type) {
	case nil:
		return true
	case []any:
		for _, item := range value {
			if containsNull(item) {
				return true
			}
		}
	case map[string]any:
		for _, item := range value {
			if containsNull(item) {
				return true
			}
		}
	}
	return false
}
