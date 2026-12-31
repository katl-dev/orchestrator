package issues

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

type markerIdentity struct {
	Version int    `json:"version"`
	Key     string `json:"key"`
}

type markerData struct {
	markerIdentity
	*FilingOrigin
	Terminal bool `json:"terminal,omitempty"`
}

// Marker encodes the identity of a GitHub write in a comment footer.
func Marker(prefix, kind, key string) string {
	return encodeMarker(prefix, kind, markerData{markerIdentity: markerIdentity{Version: 1, Key: key}})
}

// FilingMarker keeps the draft key independent of the inherited bounds.
func FilingMarker(prefix, kind, key string, origin FilingOrigin) string {
	return encodeMarker(prefix, kind, markerData{markerIdentity: markerIdentity{Version: 1, Key: key}, FilingOrigin: &origin})
}

func encodeMarker(prefix, kind string, marker markerData) string {
	data, _ := json.Marshal(marker)
	return "<!-- " + prefix + ":" + kind + " " + base64.StdEncoding.EncodeToString(data) + " -->"
}

// MarkerKey reads the footer. Callers restrict lookup to App-authored bodies.
func MarkerKey(body, prefix, kind string) (string, bool) {
	var marker markerIdentity
	if err := json.Unmarshal(markerPayload(body, prefix, kind), &marker); err != nil || !marker.valid() {
		return "", false
	}
	return marker.Key, true
}

// ReadFilingMarker reads a legacy or current origin footer. Callers establish
// App authorship before using the bounds.
func ReadFilingMarker(body, prefix, kind string) (string, FilingOrigin, bool) {
	var marker markerData
	if err := json.Unmarshal(markerPayload(body, prefix, kind), &marker); err != nil || !marker.valid() {
		return "", FilingOrigin{}, false
	}
	var origin FilingOrigin
	if marker.FilingOrigin != nil {
		origin = *marker.FilingOrigin
	}
	if origin.Generation < 0 || origin.Generation > MaxFilingGeneration ||
		origin.SplitDepth < 0 || origin.SplitDepth > MaxSplitDepth {
		return "", FilingOrigin{}, false
	}
	if marker.Terminal {
		origin.SplitDepth = MaxSplitDepth
	}
	return marker.Key, origin, true
}

func (m markerIdentity) valid() bool {
	return m.Version == 1 && m.Key != ""
}

func markerPayload(body, prefix, kind string) []byte {
	// Only the footer is authoritative. Quoted text can contain marker examples.
	body = strings.TrimRight(body, "\r\n \t")
	line := body[strings.LastIndexByte(body, '\n')+1:]
	payload, ok := strings.CutPrefix(line, "<!-- "+prefix+":"+kind+" ")
	if !ok {
		return nil
	}
	payload, ok = strings.CutSuffix(payload, " -->")
	if !ok {
		return nil
	}
	data, err := base64.StdEncoding.Strict().DecodeString(payload)
	if err != nil {
		return nil
	}
	return data
}
