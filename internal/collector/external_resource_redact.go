// internal/collector/external_resource_redact.go
package collector

import (
	"regexp"
	"slices"
	"strings"
)

const redactedValue = "[REDACTED]"

// secretKeyFragments mark a key whose value may be a credential. They are
// matched against the key in lower case without "_", "-" and ".".
var secretKeyFragments = []string{
	"password", "passwd", "passphrase", "token", "apikey", "accesskey", "privatekey", "credential", "secret",
	"authorization", "basicauth", "bearer", "cookie", "connectionstring", "pwd",
}

// secretKeyNames are matched against the whole key: as fragments they would
// also match keys such as "author" and "podsNumber".
var secretKeyNames = []string{"auth", "dsn"}

// urlCredentials matches the "user:password@" or "token@" of a URL inside a
// string. The last group tells an image digest (docker-pullable://app@sha256:...)
// from a host.
var urlCredentials = regexp.MustCompile(`://[^/?#\s@]+@(sha256:[0-9a-f]{64})?`)

// redactExternalResource removes, in place, what must not leave the cluster
// from an object whose schema is unknown:
//
//   - environment variables (StripEnvVars),
//   - the value of every JSON patch operation, which can hold any part of a pod
//     spec, environment variables included,
//   - strings and numbers under a key that names a credential, also in a list.
//     An object under such a key (secretKeyRef: {name, key}) is walked as usual.
//   - the user and password, or the token, of a URL, whatever its key.
//   - every caBundle: a webhook's CA certificate, which says nothing about
//     what the webhook does and is most of its size.
//
// It works on shapes and key names, so it holds for kinds added later.
func redactExternalResource(object map[string]interface{}) {
	StripEnvVars(object)
	redactValues(object)
}

func redactValues(data interface{}) {
	switch v := data.(type) {
	case map[string]interface{}:
		delete(v, "caBundle")
		if isJSONPatchOperation(v) {
			if _, ok := v["value"]; ok {
				v["value"] = redactedValue
			}
		}
		for key, child := range v {
			if isSecretKey(key) {
				v[key] = redactScalars(child)
			}
			if s, ok := v[key].(string); ok {
				v[key] = redactURLCredentials(s)
			}
			redactValues(v[key])
		}
	case []interface{}:
		for i, child := range v {
			if s, ok := child.(string); ok {
				v[i] = redactURLCredentials(s)
			}
			redactValues(child)
		}
	}
}

func redactURLCredentials(s string) string {
	return urlCredentials.ReplaceAllStringFunc(s, func(match string) string {
		if !strings.HasSuffix(match, "@") {
			return match
		}
		return "://" + redactedValue + "@"
	})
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
	return slices.Contains(secretKeyNames, normalized)
}
