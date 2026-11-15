package dto

import (
	"encoding/json"
	"testing"
)

func TestSettingsPatchDistinguishesOmissionFromFalseAndZero(t *testing.T) {
	var patch UpdateRoomSettingsRequest
	if err := json.Unmarshal([]byte(`{"roomId":"room","isPrivate":false,"maxPlayers":0,"settings":{"turnTimeSeconds":0,"bots":[]}}`), &patch); err != nil {
		t.Fatal(err)
	}
	if patch.Name != nil || patch.GameType != nil || patch.IsPrivate == nil || *patch.IsPrivate || patch.MaxPlayers == nil || *patch.MaxPlayers != 0 {
		t.Fatalf("decoded patch = %#v", patch)
	}
}

func TestSettingsPatchRejectsNullUnknownAndWrongTypes(t *testing.T) {
	for _, raw := range []string{
		`null`, `[]`, `{"roomId":null}`, `{"name":null}`, `{"isPrivate":null}`,
		`{"gameType":null}`, `{"maxPlayers":null}`, `{"settings":null}`,
		`{"unknown":true}`, `{"isPrivate":"false"}`, `{"maxPlayers":2.5}`,
	} {
		t.Run(raw, func(t *testing.T) {
			var patch UpdateRoomSettingsRequest
			if err := json.Unmarshal([]byte(raw), &patch); err == nil {
				t.Fatalf("invalid patch accepted: %s", raw)
			}
		})
	}
}
