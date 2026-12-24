// internal/collector/external_resource_redact.go
package collector

import "strings"

const redactedValue = "[REDACTED]"

// secretKeyFragments mark a key whose value may be a credential. They are
// matched against the key in lower case without "_", "-" and ".".
var secretKeyFragments = []string{
	"password", "passwd", "passphrase", "token", "apikey", "accesskey", "privatekey", "credential", "secret",
	"authorization",
}

// redactExternalResource removes, in place, what must not leave the cluster
// from an object whose schema is unknown:
//
//   - environment variables (StripEnvVars),
//   - the value of every JSON patch operation, which can hold any part of a pod
//     spec, environment variables included,
//   - strings and numbers under a key that names a credential, also in a list.
//     An object under such a key (secretKeyRef: {name, key}) is walked as usual.
//
// It works on shapes and key names, so it holds for kinds added later.
func redactExternalResource(object map[string]interface{}) {
	StripEnvVars(object)
	redactValues(object)
}

func redactValues(data interface{}) {
	switch v := data.(type) {
	case map[string]interface{}:
		if isJSONPatchOperation(v) {
			if _, ok := v["value"]; ok {
				v["value"] = redactedValue
			}
		}
		for key, child := range v {
			if isSecretKey(key) {
				v[key] = redactScalars(child)
			}
			redactValues(v[key])
		}
	case []interface{}:
		for _, child := range v {
			redactValues(child)
		}
	}
}

// redactScalars returns data with every non-empty string and every number
// replaced, looking into lists but not into objects.
func redactScalars(data interface{}) interface{} {
	switch v := data.(type) {
	case map[string]interface{}, bool, nil:
		return v
	case []interface{}:
		for i := range v {
			v[i] = redactScalars(v[i])
		}
		return v
	case string:
		if v == "" {
			return v
		}
	}
	return redactedValue
}

func isJSONPatchOperation(m map[string]interface{}) bool {
	_, hasOp := m["op"].(string)
	_, hasPath := m["path"].(string)
	return hasOp && hasPath
}

func isSecretKey(key string) bool {
	normalized := strings.NewReplacer("_", "", "-", "", ".", "").Replace(strings.ToLower(key))
	for _, fragment := range secretKeyFragments {
		if strings.Contains(normalized, fragment) {
			return true
		}
	}
	return false
}
