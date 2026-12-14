package runtimeconfig

// Defaults shared by the runtime surfaces and the controller projection /
// Worker-env mirror layers. Declaring them once keeps a surface default, the
// runtime.yaml projection and the env mirror from drifting apart.
//
// The Pi image lives in a separate repository and cannot import these values.
// scripts/pi_agent_config.py keeps a DEFAULT_MAX_TOKENS fallback for documents
// that omit desired.model.maxTokens; the controller projects
// DefaultModelMaxTokens whenever it projects a Pi model, so the Python value is
// only a legacy/partial-document safety net and must be kept in sync manually.
const (
	// DefaultModelWire is the model API family used when no surface override
	// is configured.
	DefaultModelWire = "openai-completions"

	// DefaultModelMaxTokens is the output-token budget used when no surface
	// override is configured.
	DefaultModelMaxTokens = 16384

	// DefaultPiCompactionReserveTokens is the Pi settings.json compaction
	// reserve-token default declared on the Pi surface.
	DefaultPiCompactionReserveTokens = 16384

	// DefaultPiPackageOpTimeoutSeconds is the Pi bridge package-operation
	// timeout default; it must match scripts/pi_matrix_bridge.py (600).
	DefaultPiPackageOpTimeoutSeconds = 600
)
