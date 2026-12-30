package issue

type TemplateLineEdit struct {
	At      Location `json:"at"`
	Text    *string  `json:"text"`
	Replace []string `json:"replace"`
}
