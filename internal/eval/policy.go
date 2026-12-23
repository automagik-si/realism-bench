package eval

import "time"

// Policy holds every tunable Realism-Bench v1.0 gate threshold in one place.
// Changing any DEFAULT from the specification is a 1-line edit here.
type Policy struct {
	// Gate is the version of the checks, see runstore.EvalReport. 0 leaves it to the season of the run.
	Gate int

	// Dependencies & imports
	PinnedThreeVersion string
	PinnedThreeSHA256  string // HashDirSHA256 of the installed package, checked since the season gate
	AllowedDevDeps     []string
	AllowedAddonPrefix []string
	AllowedAddonExact  []string
	BannedAddonPrefix  []string
	BannedAddonExact   []string
	AllowedDistExts    []string

	// First-party literal-data budgets
	OpaqueMinBytes       int
	OpaqueMaxGzipRatio   float64
	MaxSingleOpaqueBytes int
	MaxTotalOpaqueBytes  int
	MaxSingleArrayElems  int
	MaxTotalArrayElems   int
	MaxDistBase64Run     int

	// Tile-based determinism, parity, motion & counterfactual gates (0..255 RGB scale)
	TileSizePx               int
	DeterminismMaxTileMAE    float64
	ParityP99TileMAE         float64
	SeedDiffTileMinMAE       float64
	SeedDiffMinTileFraction  float64
	MinLumaStdDev            float64
	MinMotionMaxTileMAE      float64
	CounterfactualMinTileMAE float64
	TemporalSpikeTileMAE     float64
	// OffRailMinTileMAE is the minimum max-tile MAE an off-rail free-cam frame must differ from
	// the on-rail checkpoint (and left from right) so a scene that ignores setCamera cannot pass.
	OffRailMinTileMAE float64

	// Rail conformance tolerances
	RailPosTolM    float64
	RailDirTolDeg  float64
	RailVFovTolDeg float64

	// Seek & real-time performance
	SeekRandomTimeout time.Duration
	SeekStepTimeout   time.Duration
	RealtimeMinAvgFPS float64
	RealtimeMaxP95Ms  float64
	StallThresholdMs  float64
	MaxWindowStalls   int

	// Master video encode (identical for synthetic & real takes)
	FFmpegPreset string
	FFmpegCRF    int
}

func DefaultPolicy() Policy {
	return Policy{
		PinnedThreeVersion: "0.187.0",
		PinnedThreeSHA256:  "e8e8626eb9468c08af6050bb7610191fa2d3d68e78c8eebac7daa380427eefba",
		AllowedDevDeps:     []string{"vite", "esbuild", "typescript"},
		AllowedAddonPrefix: []string{
			"three/addons/controls/",
			"three/examples/jsm/controls/",
		},
		AllowedAddonExact: []string{
			"three/addons/postprocessing/EffectComposer.js",
			"three/addons/postprocessing/Pass.js",
			"three/addons/postprocessing/RenderPass.js",
			"three/addons/postprocessing/ShaderPass.js",
			"three/addons/postprocessing/OutputPass.js",
			"three/addons/shaders/CopyShader.js",
			"three/addons/shaders/OutputShader.js",
			"three/addons/lights/RectAreaLightUniformsLib.js",
			"three/addons/lights/RectAreaLightTexturesLib.js",
		},
		BannedAddonPrefix: []string{
			"three/addons/loaders/",
			"three/addons/libs/",
			"three/addons/objects/",
			"three/examples/jsm/loaders/",
			"three/examples/jsm/libs/",
			"three/examples/jsm/objects/",
		},
		BannedAddonExact: []string{
			"three/addons/postprocessing/SMAAPass.js",
			"three/addons/tsl/display/SMAANode.js",
			"three/addons/tsl/math/Bayer.js",
			"three/addons/geometries/TeapotGeometry.js",
			"three/addons/geometries/TextGeometry.js",
		},
		AllowedDistExts: []string{".html", ".js", ".mjs", ".css"},

		OpaqueMinBytes:       1024,
		OpaqueMaxGzipRatio:   2.0,
		MaxSingleOpaqueBytes: 2048,
		MaxTotalOpaqueBytes:  16384,
		MaxSingleArrayElems:  2048,
		MaxTotalArrayElems:   8192,
		MaxDistBase64Run:     2048,

		TileSizePx:               40,
		DeterminismMaxTileMAE:    1.0,
		ParityP99TileMAE:         4.0,
		SeedDiffTileMinMAE:       2.0,
		SeedDiffMinTileFraction:  0.01,
		MinLumaStdDev:            3.5,
		MinMotionMaxTileMAE:      0.5,
		CounterfactualMinTileMAE: 2.0,
		TemporalSpikeTileMAE:     30.0,
		OffRailMinTileMAE:        2.0,

		RailPosTolM:    0.001,
		RailDirTolDeg:  0.05,
		RailVFovTolDeg: 0.01,

		SeekRandomTimeout: 10 * time.Second,
		SeekStepTimeout:   2 * time.Second,
		RealtimeMinAvgFPS: 30.0,
		RealtimeMaxP95Ms:  50.0,
		StallThresholdMs:  83.3,
		MaxWindowStalls:   1,

		FFmpegPreset: "slow",
		FFmpegCRF:    16,
	}
}
