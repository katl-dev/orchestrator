package issues

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

type markerData struct {
	Version int    `json:"version"`
	Key     string `json:"key"`
}

// Marker encodes the identity of a GitHub write in a comment footer.
func Marker(prefix, kind, key string) string {
	data, _ := json.Marshal(markerData{Version: 1, Key: key})
	return "<!-- " + prefix + ":" + kind + " " + base64.StdEncoding.EncodeToString(data) + " -->"
}

// MarkerKey reads the footer. Callers restrict lookup to App-authored bodies.
func MarkerKey(body, prefix, kind string) (string, bool) {
	// Only the footer is authoritative. Quoted text can contain marker examples.
	body = strings.TrimRight(body, "\r\n \t")
	line := body[strings.LastIndexByte(body, '\n')+1:]
	payload, ok := strings.CutPrefix(line, "<!-- "+prefix+":"+kind+" ")
	if !ok {
		return "", false
	}
	payload, ok = strings.CutSuffix(payload, " -->")
	if !ok {
		return "", false
	}
	data, err := base64.StdEncoding.Strict().DecodeString(payload)
	if err != nil {
		return "", false
	}
	var marker markerData
	if err := json.Unmarshal(data, &marker); err != nil || marker.Version != 1 || marker.Key == "" {
		return "", false
	}
	return marker.Key, true
}
