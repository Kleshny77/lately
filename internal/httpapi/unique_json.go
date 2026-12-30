package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// readUniqueJSON protects purchase commands from ambiguous object members.
// Reading through readJSON retains the existing body limit and single-value
// requirement. Typed decoding still applies the existing unknown-field rules.
func readUniqueJSON(w http.ResponseWriter, r *http.Request, input any, limit int64) bool {
	var body json.RawMessage
	if !readJSON(w, r, &body, limit) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil {
		invalid(w, "body")
		return false
	}

	// RawMessage decoding already checked JSON syntax and nesting depth.
	tokens := json.NewDecoder(bytes.NewReader(body))
	tokens.UseNumber()
	if !uniqueJSONValue(tokens) {
		invalid(w, "body")
		return false
	}
	return true
}

func uniqueJSONValue(tokens *json.Decoder) bool {
	token, err := tokens.Token()
	if err != nil {
		return false
	}
	switch token {
	case json.Delim('{'):
		var names []string
		for tokens.More() {
			key, err := tokens.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return false
			}
			// encoding/json matches struct fields using Unicode simple case
			// folding. Compare the decoded keys with the same equivalence.
			for _, previous := range names {
				if strings.EqualFold(name, previous) {
					return false
				}
			}
			names = append(names, name)
			if !uniqueJSONValue(tokens) {
				return false
			}
		}
		end, err := tokens.Token()
		return err == nil && end == json.Delim('}')
	case json.Delim('['):
		for tokens.More() {
			if !uniqueJSONValue(tokens) {
				return false
			}
		}
		end, err := tokens.Token()
		return err == nil && end == json.Delim(']')
	default:
		_, delimiter := token.(json.Delim)
		return !delimiter
	}
}
