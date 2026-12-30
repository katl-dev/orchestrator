package ledger

type ExecutionEvidence struct {
	Commit         string `json:"commit"`
	Tree           string `json:"tree"`
	Shell          string `json:"shell"`
	Machine        string `json:"machine"`
	Harness        string `json:"harness,omitempty"`
	HarnessVersion string `json:"harness_version,omitempty"`
}
