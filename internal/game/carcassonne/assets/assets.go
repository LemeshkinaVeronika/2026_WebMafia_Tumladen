package assets

import _ "embed"

//go:embed base_tiles.json
var BaseTilesJSON []byte

//go:embed inns_cathedrals.json
var InnsCathedralsTilesJSON []byte

//go:embed traders_builders.json
var TradersBuildersTilesJSON []byte
