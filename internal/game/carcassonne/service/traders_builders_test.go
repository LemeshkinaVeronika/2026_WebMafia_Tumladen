package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	carcassonneDTO "github.com/webmafia/tumladan/internal/game/carcassonne/dto"
	gameService "github.com/webmafia/tumladan/internal/game/service"
)

func TestTradersAndBuildersDeckRequiresEnabledExpansion(t *testing.T) {
	catalog, err := NewAssetTileCatalog()
	if err != nil {
		t.Fatalf("NewAssetTileCatalog() error = %v", err)
	}
	baseCount := len(catalog.Deck(nil))
	innsCount := len(catalog.Deck([]string{ExpansionInnsAndCathedrals}))
	expansionTiles := catalog.expansionDefinitions[ExpansionTradersAndBuilders]
	if len(expansionTiles) != 23 {
		t.Fatalf("traders tile definitions = %d, want 23", len(expansionTiles))
	}
	for _, tile := range expansionTiles {
		if tile.Count != 1 {
			t.Fatalf("%s count = %d, want 1", tile.TileID, tile.Count)
		}
	}

	for _, tc := range []struct {
		name       string
		expansions []string
		wantCount  int
		wantNew    int
	}{
		{name: "base", wantCount: baseCount},
		{name: "inns only", expansions: []string{ExpansionInnsAndCathedrals}, wantCount: innsCount},
		{name: "traders only", expansions: []string{ExpansionTradersAndBuilders}, wantCount: baseCount + 23, wantNew: 1},
		{name: "both", expansions: []string{ExpansionInnsAndCathedrals, ExpansionTradersAndBuilders}, wantCount: innsCount + 23, wantNew: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deck := catalog.Deck(tc.expansions)
			if len(deck) != tc.wantCount {
				t.Fatalf("deck size = %d, want %d", len(deck), tc.wantCount)
			}
			counts := make(map[string]int)
			for _, tileID := range deck {
				counts[tileID]++
			}
			for _, tile := range expansionTiles {
				if counts[tile.TileID] != tc.wantNew {
					t.Fatalf("%s count = %d, want %d", tile.TileID, counts[tile.TileID], tc.wantNew)
				}
			}
		})
	}
}

func TestNormalizeRoomSettingsAcceptsTradersAndBuilders(t *testing.T) {
	engine := &Engine{}
	raw, err := engine.NormalizeRoomSettings(json.RawMessage(`{"expansions":[" traders_and_builders ","inns_and_cathedrals","traders_and_builders",""]}`))
	if err != nil {
		t.Fatalf("NormalizeRoomSettings() error = %v", err)
	}
	var settings carcassonneDTO.RoomSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	want := []string{ExpansionTradersAndBuilders, ExpansionInnsAndCathedrals}
	if !reflect.DeepEqual(settings.Expansions, want) {
		t.Fatalf("normalized expansions = %v, want %v", settings.Expansions, want)
	}
	if _, err := engine.NormalizeRoomSettings(json.RawMessage(`{"expansions":["traders_and_builders","unknown"]}`)); !errors.Is(err, gameService.ErrInvalidRoomSettings) {
		t.Fatalf("unknown expansion error = %v, want ErrInvalidRoomSettings", err)
	}

	tradersSettings, err := engine.NormalizeRoomSettings(json.RawMessage(`{"expansions":["traders_and_builders"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ValidateRoomConfig(5, tradersSettings); err != nil {
		t.Fatalf("five-player traders room error = %v", err)
	}
	if err := engine.ValidateRoomConfig(6, tradersSettings); !errors.Is(err, gameService.ErrInvalidRoomConfig) {
		t.Fatalf("six-player traders room error = %v, want ErrInvalidRoomConfig", err)
	}
	if err := engine.ValidateRoomConfig(6, raw); err != nil {
		t.Fatalf("six-player room with both expansions error = %v", err)
	}
}

func TestCastleWithRightRoadKeepsFieldsSeparateAtEveryRotation(t *testing.T) {
	engine := testEngine(t)
	for _, rotation := range []int{0, 90, 180, 270} {
		t.Run(fmt.Sprint(rotation), func(t *testing.T) {
			tile := carcassonneDTO.PlacedTile{InstanceID: "castle", TileID: "castle-with-right-road", Rotation: rotation}
			state := carcassonneDTO.GameState{
				Board:          []carcassonneDTO.PlacedTile{tile},
				LastPlacedTile: &tile,
				Players: []carcassonneDTO.PlayerState{
					{ActorID: "actor-a", MeeplesLeft: 6},
					{ActorID: "actor-b", MeeplesLeft: 7},
				},
				Meeples: []carcassonneDTO.PlacedMeeple{
					{TileInstanceID: tile.InstanceID, ZoneID: "field_1", ActorID: "actor-a"},
				},
			}
			if engine.canPlaceMeeple(state, "actor-b", "field_1") {
				t.Fatal("allowed a farmer on the occupied field")
			}
			if !engine.canPlaceMeeple(state, "actor-b", "field_2") {
				t.Fatal("rejected a farmer on the field across the road")
			}

			// Close the city: each field should score it independently.
			neighbor, _ := borderNeighbor(rotateSegment(carcassonneDTO.SegmentTopCenter, rotation))
			state.Board = append(state.Board, carcassonneDTO.PlacedTile{
				InstanceID: "city-cap", TileID: "city_cap", X: neighbor.DX, Y: neighbor.DY, Rotation: normalizeRotation(rotation + 180),
			})
			state.Meeples = append(state.Meeples, carcassonneDTO.PlacedMeeple{
				TileInstanceID: tile.InstanceID, ZoneID: "field_2", ActorID: "actor-b",
			})
			if err := engine.scoreFinalFeatures(&state); err != nil {
				t.Fatalf("scoreFinalFeatures() error = %v", err)
			}
			for _, player := range state.Players {
				if player.Score != 3 {
					t.Fatalf("%s farmer score = %d, want 3", player.ActorID, player.Score)
				}
			}
		})
	}
}

func TestCastleWithRightRoadEndsRoadAtCityAtEveryRotation(t *testing.T) {
	engine := testEngine(t)
	for _, rotation := range []int{0, 90, 180, 270} {
		t.Run(fmt.Sprint(rotation), func(t *testing.T) {
			tile := carcassonneDTO.PlacedTile{InstanceID: "castle", TileID: "castle-with-right-road", Rotation: rotation}
			neighbor, _ := borderNeighbor(rotateSegment(carcassonneDTO.SegmentRightCenter, rotation))
			state := carcassonneDTO.GameState{Board: []carcassonneDTO.PlacedTile{
				tile,
				{InstanceID: "road", TileID: "road_straight", X: neighbor.DX, Y: neighbor.DY, Rotation: normalizeRotation(rotation + 90)},
			}}
			road, err := engine.buildFeature(state, placedZoneRef{TileInstanceID: tile.InstanceID, ZoneID: "road_1"})
			if err != nil {
				t.Fatalf("buildFeature() error = %v", err)
			}
			if road.Type != carcassonneDTO.ZoneTypeRoad || len(road.Zones) != 2 || road.OpenEdges != 1 {
				t.Fatalf("road feature = %+v, want two road zones and one open edge", road)
			}
		})
	}
}

func TestTradersSpecialTilesKeepRoadsAndFieldsIndependent(t *testing.T) {
	engine := testEngine(t)
	for _, tc := range []struct {
		tileID      string
		roadGroups  [][]carcassonneDTO.ZoneSegment
		fields      int
		monasteries int
	}{
		{"monastery-with-three-roads", [][]carcassonneDTO.ZoneSegment{{carcassonneDTO.SegmentTopCenter}, {carcassonneDTO.SegmentRightCenter}, {carcassonneDTO.SegmentBottomCenter}}, 3, 1},
		{"road-cross-with-bridge", [][]carcassonneDTO.ZoneSegment{{carcassonneDTO.SegmentTopCenter, carcassonneDTO.SegmentBottomCenter}, {carcassonneDTO.SegmentLeftCenter, carcassonneDTO.SegmentRightCenter}}, 4, 0},
		{"city-with-bridge-and-cottage", [][]carcassonneDTO.ZoneSegment{{carcassonneDTO.SegmentBottomCenter}, {carcassonneDTO.SegmentLeftCenter}}, 3, 0},
	} {
		for _, rotation := range []int{0, 90, 180, 270} {
			t.Run(fmt.Sprintf("%s/%d", tc.tileID, rotation), func(t *testing.T) {
				tile := carcassonneDTO.PlacedTile{InstanceID: "special", TileID: tc.tileID, Rotation: rotation}
				state := carcassonneDTO.GameState{
					Board: []carcassonneDTO.PlacedTile{tile}, LastPlacedTile: &tile,
					Players: []carcassonneDTO.PlayerState{{ActorID: "owner", MeeplesLeft: 6}, {ActorID: "candidate", MeeplesLeft: 7}},
				}
				def, ok := engine.catalog.Get(tc.tileID)
				if !ok {
					t.Fatal("missing special tile")
				}
				fields, roads, monasteries := []string{}, 0, 0
				for _, zone := range def.Zones {
					switch zone.Type {
					case carcassonneDTO.ZoneTypeField:
						fields = append(fields, zone.ZoneID)
					case carcassonneDTO.ZoneTypeRoad:
						roads++
					case carcassonneDTO.ZoneTypeMonastery:
						monasteries++
					}
				}
				if len(fields) != tc.fields || roads != len(tc.roadGroups) || monasteries != tc.monasteries {
					t.Fatalf("zones: %d fields, %d roads, %d monasteries; want %d fields, %d roads, %d monasteries", len(fields), roads, monasteries, tc.fields, len(tc.roadGroups), tc.monasteries)
				}

				roadIDs := make([]string, 0, len(tc.roadGroups))
				for _, endpoints := range tc.roadGroups {
					zoneID := ""
					for _, endpoint := range endpoints {
						ref, err := engine.findNeighborZoneBySegment(state, 0, 0, carcassonneDTO.ZoneTypeRoad, rotateSegment(endpoint, rotation))
						if err != nil || ref == nil {
							t.Fatalf("road endpoint %s: ref=%v, error=%v", endpoint, ref, err)
						}
						if zoneID != "" && zoneID != ref.ZoneID {
							t.Fatalf("opposite bridge endpoints belong to different roads: %s and %s", zoneID, ref.ZoneID)
						}
						zoneID = ref.ZoneID
					}
					road, err := engine.buildFeature(state, placedZoneRef{TileInstanceID: tile.InstanceID, ZoneID: zoneID})
					if err != nil || road.OpenEdges != len(endpoints) {
						t.Fatalf("road %s: feature=%+v, error=%v; want %d open edges", zoneID, road, err, len(endpoints))
					}
					roadIDs = append(roadIDs, zoneID)
				}
				for _, zones := range [][]string{roadIDs, fields} {
					for occupiedIndex, occupied := range zones {
						state.Meeples = []carcassonneDTO.PlacedMeeple{{TileInstanceID: tile.InstanceID, ZoneID: occupied, ActorID: "owner"}}
						for candidateIndex, candidate := range zones {
							if got, want := engine.canPlaceMeeple(state, "candidate", candidate), candidateIndex != occupiedIndex; got != want {
								t.Fatalf("occupied %s, candidate %s: canPlaceMeeple=%t, want %t", occupied, candidate, got, want)
							}
						}
					}
				}
			})
		}
	}
}

func TestTileCatalogPreservesOptionalZoneMetadata(t *testing.T) {
	engine := testEngine(t)
	raw, err := engine.BuildTileCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"tradeGood":""`) {
		t.Fatal("empty trade goods should be omitted")
	}
	var items []carcassonneDTO.TileCatalogItem
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatal(err)
	}
	seen := make(map[carcassonneDTO.TradeGood]bool)
	seenEmptyAdjacency := false
	for _, item := range items {
		definition, _ := engine.catalog.Get(item.TileID)
		for i, zone := range item.Zones {
			if zone.TradeGood != definition.Zones[i].TradeGood {
				t.Fatalf("%s/%s lost trade good in catalog projection", item.TileID, zone.ZoneID)
			}
			if !reflect.DeepEqual(zone.AdjacentCityZoneIDs, definition.Zones[i].AdjacentCityZoneIDs) {
				t.Fatalf("%s/%s lost adjacent city references in catalog projection", item.TileID, zone.ZoneID)
			}
			if zone.AdjacentCityZoneIDs != nil && len(zone.AdjacentCityZoneIDs) == 0 {
				seenEmptyAdjacency = true
			}
			seen[zone.TradeGood] = true
		}
	}
	for _, good := range []carcassonneDTO.TradeGood{carcassonneDTO.TradeGoodWine, carcassonneDTO.TradeGoodGrain, carcassonneDTO.TradeGoodCloth} {
		if !seen[good] {
			t.Errorf("catalog is missing trade good %s", good)
		}
	}
	if !seenEmptyAdjacency {
		t.Error("catalog lost explicit empty adjacent city references")
	}
}

func TestFieldScoringUsesOnlyDeclaredCities(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cities []string
		want   int
	}{
		{"declared city", []string{"city_1"}, 3},
		{"no declared cities", []string{}, 0},
	} {
		for _, rotation := range []int{0, 90, 180, 270} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, rotation), func(t *testing.T) {
				engine := testEngine(t)
				catalog := engine.catalog.(*AssetTileCatalog)
				definition, _ := catalog.Get("city_cap")
				definition.Zones = append([]carcassonneDTO.ZoneDefinition(nil), definition.Zones...)
				for i := range definition.Zones {
					if definition.Zones[i].ZoneID == "field_1" {
						definition.Zones[i].AdjacentCityZoneIDs = tc.cities
					}
				}
				catalog.byID[definition.TileID] = definition
				tile := carcassonneDTO.PlacedTile{InstanceID: "cap", TileID: "city_cap", Rotation: rotation}
				neighbor, _ := borderNeighbor(rotateSegment(carcassonneDTO.SegmentTopCenter, rotation))
				state := carcassonneDTO.GameState{
					Board: []carcassonneDTO.PlacedTile{
						tile,
						{InstanceID: "closing-cap", TileID: "city_cap", X: neighbor.DX, Y: neighbor.DY, Rotation: normalizeRotation(rotation + 180)},
					},
					Players: []carcassonneDTO.PlayerState{{ActorID: "farmer"}},
					Meeples: []carcassonneDTO.PlacedMeeple{{TileInstanceID: tile.InstanceID, ZoneID: "field_1", ActorID: "farmer"}},
				}
				if err := engine.scoreFinalFeatures(&state); err != nil {
					t.Fatal(err)
				}
				if state.Players[0].Score != tc.want {
					t.Fatalf("farmer score = %d, want %d", state.Players[0].Score, tc.want)
				}
			})
		}
	}
}

func TestValidateTileDefinitionsRejectsInvalidAdjacentCities(t *testing.T) {
	engine := testEngine(t)
	for _, tc := range []struct {
		zoneID string
		cities []string
		valid  bool
	}{
		{"field_1", []string{"city_1"}, true},
		{"field_1", []string{}, true},
		{"field_1", nil, false},
		{"field_1", []string{"missing"}, false},
		{"field_1", []string{"road_1"}, false},
		{"road_1", []string{"city_1"}, false},
		{"city_1", []string{}, false},
	} {
		t.Run(fmt.Sprintf("%s/%v", tc.zoneID, tc.cities), func(t *testing.T) {
			definition, _ := engine.catalog.Get("start_tile")
			definition.Zones = append([]carcassonneDTO.ZoneDefinition(nil), definition.Zones...)
			for i := range definition.Zones {
				if definition.Zones[i].ZoneID == tc.zoneID {
					definition.Zones[i].AdjacentCityZoneIDs = tc.cities
				}
			}
			err := validateTileDefinitions([]carcassonneDTO.TileDefinition{definition})
			if tc.valid && err != nil || !tc.valid && (err == nil || !strings.Contains(err.Error(), "adjacent city")) {
				t.Fatalf("validation error = %v, valid=%t", err, tc.valid)
			}
		})
	}
}

func TestExplicitAdjacencyAllowsEnclosedFieldBesideBoundaryField(t *testing.T) {
	engine := testEngine(t)
	start, _ := engine.catalog.Get("start_tile")
	definition, ok := engine.catalog.Get("city-bridge-wine-south-city")
	if !ok {
		t.Fatal("missing tile with enclosed field")
	}
	if err := validateTileDefinitions([]carcassonneDTO.TileDefinition{start, definition}); err != nil {
		t.Fatalf("valid enclosed field rejected: %v", err)
	}
	definition.Zones = append([]carcassonneDTO.ZoneDefinition(nil), definition.Zones...)
	for i := range definition.Zones {
		zone := &definition.Zones[i]
		if zone.ZoneID == "field_2" && reflect.DeepEqual(zone.Segments, []carcassonneDTO.ZoneSegment{carcassonneDTO.SegmentCenter}) {
			zone.AdjacentCityZoneIDs = nil
			if err := validateTileDefinitions([]carcassonneDTO.TileDefinition{start, definition}); err == nil {
				t.Fatal("field without required city references passed validation")
			}
			return
		}
	}
	t.Fatal("missing enclosed field")
}

func TestInternalCitySpurScoresBothNarrowFields(t *testing.T) {
	engine := testEngine(t)
	for _, rotation := range []int{0, 90, 180, 270} {
		t.Run(fmt.Sprint(rotation), func(t *testing.T) {
			tile := carcassonneDTO.PlacedTile{InstanceID: "spur", TileID: "city-south-west-cloth-two-roads", Rotation: rotation}
			state := carcassonneDTO.GameState{
				Board:   []carcassonneDTO.PlacedTile{tile},
				Players: []carcassonneDTO.PlayerState{{ActorID: "north-farmer"}, {ActorID: "east-farmer"}},
				Meeples: []carcassonneDTO.PlacedMeeple{
					{TileInstanceID: tile.InstanceID, ZoneID: "field_2", ActorID: "north-farmer"},
					{TileInstanceID: tile.InstanceID, ZoneID: "field_3", ActorID: "east-farmer"},
				},
			}
			for i, edge := range []carcassonneDTO.ZoneSegment{carcassonneDTO.SegmentBottomCenter, carcassonneDTO.SegmentLeftCenter} {
				neighbor, _ := borderNeighbor(rotateSegment(edge, rotation))
				state.Board = append(state.Board, carcassonneDTO.PlacedTile{
					InstanceID: fmt.Sprintf("cap-%d", i), TileID: "city_cap", X: neighbor.DX, Y: neighbor.DY, Rotation: normalizeRotation(rotation + i*90),
				})
			}
			if err := engine.scoreFinalFeatures(&state); err != nil {
				t.Fatal(err)
			}
			for _, player := range state.Players {
				if player.Score != 3 {
					t.Fatalf("%s score = %d, want 3 for the completed internal city", player.ActorID, player.Score)
				}
			}
		})
	}
}

func TestValidateTileDefinitionsRejectsInvalidTradeGoods(t *testing.T) {
	engine := testEngine(t)
	for _, tc := range []struct {
		zoneType carcassonneDTO.ZoneType
		good     carcassonneDTO.TradeGood
		valid    bool
	}{
		{carcassonneDTO.ZoneTypeCity, carcassonneDTO.TradeGoodWine, true},
		{carcassonneDTO.ZoneTypeCity, carcassonneDTO.TradeGoodGrain, true},
		{carcassonneDTO.ZoneTypeCity, carcassonneDTO.TradeGoodCloth, true},
		{carcassonneDTO.ZoneTypeCity, "beer", false},
		{carcassonneDTO.ZoneTypeRoad, carcassonneDTO.TradeGoodWine, false},
		{carcassonneDTO.ZoneTypeField, carcassonneDTO.TradeGoodGrain, false},
		{carcassonneDTO.ZoneTypeField, "", true},
	} {
		t.Run(fmt.Sprintf("%s/%s", tc.zoneType, tc.good), func(t *testing.T) {
			definition, _ := engine.catalog.Get("start_tile")
			definition.Zones = append([]carcassonneDTO.ZoneDefinition(nil), definition.Zones...)
			for i := range definition.Zones {
				if definition.Zones[i].Type == tc.zoneType {
					definition.Zones[i].TradeGood = tc.good
					break
				}
			}
			err := validateTileDefinitions([]carcassonneDTO.TileDefinition{definition})
			if tc.valid && err != nil || !tc.valid && (err == nil || !strings.Contains(err.Error(), "trade good")) {
				t.Fatalf("validation error = %v, valid=%t", err, tc.valid)
			}
		})
	}
}
