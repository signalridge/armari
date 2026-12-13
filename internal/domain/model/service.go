package model

// ServiceCapabilities states what a parser service gives armari: the features
// of the DocJSON it produces, how precise its coordinates are and which engine
// or model sits behind the address. Version and engine come from the probe when
// the service reports them; the feature list is static knowledge per engine
// that the probe can narrow (docs/subsystems/parse-fields.md).
type ServiceCapabilities struct {
	// Engine is the pipeline behind the service ("paddleocr-vl", "pp-structurev3", "grobid", ...).
	Engine string `json:"engine,omitempty"`
	// Model is the model or backend the service reports, when it does.
	Model string `json:"model,omitempty"`
	// Provides lists the Cap* features.
	Provides []string `json:"provides,omitempty"`
	// Coords is the coordinate quality: none, block or sentence.
	Coords string `json:"coords,omitempty"`
	// Languages is a short statement of the languages the engine reads.
	Languages string `json:"languages,omitempty"`
	// Source is CapSourceProbe when the service itself revealed Engine, else CapSourceStatic.
	Source string `json:"source,omitempty"`
}

// ServiceStatusInfo describes the runtime availability and config of an external service.
type ServiceStatusInfo struct {
	Service    string `json:"service"`
	URL        string `json:"url"`
	Loopback   bool   `json:"loopback"`
	Confirmed  bool   `json:"confirmed"`
	Enabled    bool   `json:"enabled"`
	Mode       string `json:"mode,omitempty"` // "cloud" for a cloud parser (MinerU, PaddleOCR), else empty
	Available  bool   `json:"available"`
	Version    string `json:"version,omitempty"`
	Error      string `json:"error,omitempty"`
	CheckedAt  int64  `json:"checked_at"`
	Generation uint64 `json:"generation"`
	// Capabilities is what the service delivers; nil while it is disabled or unprobed.
	Capabilities *ServiceCapabilities `json:"capabilities,omitempty"`
}
