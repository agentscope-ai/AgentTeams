package resources

import (
	"encoding/json"
	"reflect"
	"strings"
)

// mergeProjectionDocument overlays a response-derived document on an existing
// CR projection. Response-owned fields are authoritative (including empty
// arrays/maps/strings); fields not represented by the response are preserved.
// specType/statusType describe the known response fields so omitted zero
// values are written explicitly before merging.
func mergeProjectionDocument(existing, incoming []byte, specType, statusType reflect.Type, replaceKeys, preserveKeys []string) ([]byte, error) {
	var overlay map[string]any
	if err := json.Unmarshal(incoming, &overlay); err != nil {
		return nil, err
	}
	preserve := make(map[string]bool, len(preserveKeys))
	for _, key := range preserveKeys {
		preserve[key] = true
	}
	if spec, ok := overlay["spec"].(map[string]any); ok && specType != nil {
		fillMissingZeroFields(spec, specType, preserve)
	}
	if status, ok := overlay["status"].(map[string]any); ok && statusType != nil {
		fillMissingZeroFields(status, statusType, preserve)
	}
	raw, err := json.Marshal(overlay)
	if err != nil {
		return nil, err
	}
	return mergeJSONDocuments(existing, raw, replaceKeys...)
}

func fillMissingZeroFields(dst map[string]any, typ reflect.Type, preserve map[string]bool) {
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		name := jsonFieldName(field)
		if name == "" || preserve[name] {
			continue
		}
		if _, ok := dst[name]; ok {
			continue
		}
		zero, err := json.Marshal(reflect.Zero(field.Type).Interface())
		if err != nil {
			continue
		}
		var value any
		if err := json.Unmarshal(zero, &value); err == nil {
			dst[name] = value
		}
	}
}

func jsonFieldName(field reflect.StructField) string {
	tag := field.Tag.Get("json")
	if tag == "" || tag == "-" {
		return ""
	}
	return strings.Split(tag, ",")[0]
}
