package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// maxCustomConfigMapBytes caps the JSON of one ConfigMap's content. A larger
// one is sent without content.
const maxCustomConfigMapBytes = 512 * 1024

// CustomConfigMapKeyStatus says what happened to one data key. The values are
// on the wire: dakr stores them and the web explains them.
type CustomConfigMapKeyStatus string

const (
	// CustomConfigMapKeySent: the content was sent, with credentials redacted.
	CustomConfigMapKeySent CustomConfigMapKeyStatus = "sent"
	// CustomConfigMapKeyUnparseable: several lines that are neither a YAML nor a
	// JSON object or list, so nothing can tell which part is a credential.
	CustomConfigMapKeyUnparseable CustomConfigMapKeyStatus = "unparseable"
	// CustomConfigMapKeyCredential: the key itself names a credential.
	CustomConfigMapKeyCredential CustomConfigMapKeyStatus = "credential"
	// CustomConfigMapKeyBinary: the key is in binaryData.
	CustomConfigMapKeyBinary CustomConfigMapKeyStatus = "binary"
	// CustomConfigMapKeyTooLarge: the ConfigMap is over maxCustomConfigMapBytes.
	CustomConfigMapKeyTooLarge CustomConfigMapKeyStatus = "too_large"
)

// withheldValue replaces a nested multi-line string that cannot be checked.
const withheldValue = "[WITHHELD]"

// CustomConfigMapKey is the outcome for one data key.
type CustomConfigMapKey struct {
	Key    string                   `json:"key"`
	Status CustomConfigMapKeyStatus `json:"status"`
}

// CustomConfigMapPayload is everything that leaves the cluster for one
// ConfigMap. Annotations are left out on purpose: last-applied-configuration
// can hold an unredacted copy of the whole object.
type CustomConfigMapPayload struct {
	UID               string                 `json:"uid"`
	Namespace         string                 `json:"namespace"`
	Name              string                 `json:"name"`
	Labels            map[string]string      `json:"labels,omitempty"`
	CreationTimestamp string                 `json:"creationTimestamp,omitempty"`
	Data              map[string]interface{} `json:"data,omitempty"`
	Keys              []CustomConfigMapKey   `json:"keys,omitempty"`
}

// SanitizeCustomConfigMap builds the payload for the given data keys of cm. No
// status or error it returns contains any part of a value.
func SanitizeCustomConfigMap(cm *corev1.ConfigMap, keys []string) (CustomConfigMapPayload, error) {
	// Checked before any parsing, which can take far longer than the size says.
	size := 0
	for _, key := range keys {
		size += len(cm.Data[key])
	}
	tooLarge := size > maxCustomConfigMapBytes

	payload := customConfigMapIdentity(cm)
	payload.Labels = sanitizeLabels(cm.Labels)
	payload.Data = map[string]interface{}{}
	payload.Keys = make([]CustomConfigMapKey, 0, len(keys))
	if !cm.CreationTimestamp.IsZero() {
		payload.CreationTimestamp = cm.CreationTimestamp.UTC().Format(time.RFC3339)
	}

	for _, key := range keys {
		value, ok := cm.Data[key]
		if !ok {
			payload.Keys = append(payload.Keys, CustomConfigMapKey{Key: key, Status: CustomConfigMapKeyBinary})
			continue
		}
		if tooLarge {
			payload.Keys = append(payload.Keys, CustomConfigMapKey{Key: key, Status: CustomConfigMapKeyTooLarge})
			continue
		}
		clean, status := sanitizeCustomConfigMapValue(key, value)
		payload.Keys = append(payload.Keys, CustomConfigMapKey{Key: key, Status: status})
		if status == CustomConfigMapKeySent {
			payload.Data[key] = clean
		}
	}

	content, err := json.Marshal(payload.Data)
	if err != nil {
		// The encoder's error can quote the value.
		return CustomConfigMapPayload{}, errors.New("encoding the sanitized ConfigMap failed")
	}
	if len(content) > maxCustomConfigMapBytes {
		payload.Data = map[string]interface{}{}
		for i := range payload.Keys {
			if payload.Keys[i].Status == CustomConfigMapKeySent {
				payload.Keys[i].Status = CustomConfigMapKeyTooLarge
			}
		}
	}
	return payload, nil
}

// sanitizeLabels applies the rules for data to labels: nothing stops a user from
// putting a credential in one.
func sanitizeLabels(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels))
	for key, value := range labels {
		if value != "" && namesCredential(key) {
			value = redactedValue
		}
		out[key] = redactInline(value)
	}
	return out
}

// customConfigMapIdentity is the payload of a delete: no content at all.
func customConfigMapIdentity(meta metav1.Object) CustomConfigMapPayload {
	return CustomConfigMapPayload{
		UID:       string(meta.GetUID()),
		Namespace: meta.GetNamespace(),
		Name:      meta.GetName(),
	}
}

func sanitizeCustomConfigMapValue(key, value string) (interface{}, CustomConfigMapKeyStatus) {
	if value == "" {
		return value, CustomConfigMapKeySent
	}
	if namesCredential(key) {
		return nil, CustomConfigMapKeyCredential
	}
	value = printable(value)
	if structured, ok := parseStructured(value); ok {
		// Wrapped, so that the data key counts as a key (env).
		return sanitizeMap(map[string]interface{}{key: structured})[key], CustomConfigMapKeySent
	}
	if !isCheckable(value) {
		return nil, CustomConfigMapKeyUnparseable
	}
	return redactInline(value), CustomConfigMapKeySent
}

// credentialFragments mark a name in addition to secretKeyFragments, which are
// chosen for the fields of Kubernetes objects. People name their own settings
// more freely. Compared like those: lower case, without separators.
var credentialFragments = []string{
	"accountkey", "authkey", "clientkey", "encryptionkey", "keydata", "licensekey", "masterkey", "secretkey",
	"sessionid", "sessionkey", "sharedkey", "signingkey", "sshkey", "hmac", "jwt",
}

// credentialWords mark a name only as a whole word: "pass" is also in bypass.
var credentialWords = []string{"pass", "cred", "creds", "sig", "signature", "sas", "pem", "sid"}

var (
	nameSeparators = regexp.MustCompile(`[\s\p{Z}_.\-]+`)
	camelCase      = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	// tokenMetric is a count of tokens in a metric name, not a token.
	tokenMetric = regexp.MustCompile(`(?i)tokens?_(total|sum|count|bucket)\b`)
)

// namesCredential reports whether a name, or a text, mentions a credential.
func namesCredential(name string) bool {
	joined := strings.ToLower(nameSeparators.ReplaceAllString(name, ""))
	if isSecretKey(joined) || slices.ContainsFunc(credentialFragments, func(f string) bool {
		return strings.Contains(joined, f)
	}) {
		return true
	}
	words := strings.FieldsFunc(strings.ToLower(camelCase.ReplaceAllString(name, "$1 $2")), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return slices.ContainsFunc(words, func(word string) bool { return slices.Contains(credentialWords, word) })
}

// isCheckable reports whether redactInline can be trusted with text that did not
// parse. It cannot with several lines, with a key block, nor with one line that
// mentions a credential inside brackets: that is a document or markup.
func isCheckable(s string) bool {
	if isMultiLine(s) || strings.Contains(s, "-----BEGIN") {
		return false
	}
	return !strings.ContainsAny(s, "{[<") || !namesCredential(tokenMetric.ReplaceAllString(s, ""))
}

// printable replaces two control characters: NUL, which is valid in JSON but not
// in the Postgres jsonb column this ends up in, and the one redactInline marks
// image digests with.
func printable(s string) string {
	return strings.NewReplacer("\x00", "�", digestMark, "�").Replace(s)
}

func isMultiLine(s string) bool {
	return strings.ContainsAny(strings.TrimSpace(s), "\n\r")
}

// parseStructured decodes a YAML or JSON object or list. Several YAML documents
// become a list, so that none is dropped in silence. Anything else, a plain
// scalar included, is not structured.
func parseStructured(s string) (interface{}, bool) {
	decoder := yaml.NewDecoder(strings.NewReader(s))
	shape := jsonShaper{budget: 4 * maxCustomConfigMapBytes}
	var docs []interface{}
	for {
		var doc interface{}
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false
		}
		if doc == nil { // an empty document, such as before a leading ---
			continue
		}
		clean := shape.of(doc)
		if shape.failed {
			return nil, false
		}
		switch clean.(type) {
		case map[string]interface{}, []interface{}:
			docs = append(docs, clean)
		default:
			return nil, false
		}
	}
	switch len(docs) {
	case 0:
		return nil, false
	case 1:
		return docs[0], true
	default:
		return docs, true
	}
}

// jsonShaper turns what the YAML decoder returns into what encoding/json can
// write: string keys only, and no NaN, infinity or time.Time. It copies every
// container, so that two uses of one YAML anchor are redacted independently.
//
// It fails when two keys become the same string (1 and 1.0), since keeping
// either would depend on map order, and when anchors expand past the budget.
type jsonShaper struct {
	budget int
	failed bool
}

func (j *jsonShaper) of(v interface{}) interface{} {
	j.budget -= 8
	if j.budget < 0 {
		j.failed = true
	}
	if j.failed {
		return nil
	}
	switch t := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for key, child := range t {
			j.put(out, key, child)
		}
		return out
	case map[interface{}]interface{}:
		out := make(map[string]interface{}, len(t))
		for key, child := range t {
			j.put(out, fmt.Sprint(key), child)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, child := range t {
			out[i] = j.of(child)
		}
		return out
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return fmt.Sprint(t)
		}
	case string:
		j.budget -= len(t)
		return printable(t)
	case time.Time:
		return t.Format(time.RFC3339Nano)
	}
	return v
}

func (j *jsonShaper) put(out map[string]interface{}, key string, child interface{}) {
	j.budget -= len(key)
	key = printable(key)
	if _, taken := out[key]; taken {
		j.failed = true
	}
	out[key] = j.of(child)
}

// sanitizeMap returns m with what may be a credential replaced:
//
//   - everything under a key that names a credential,
//   - the value of a pair such as {name: DB_PASSWORD, value: x},
//   - JSON patch values, which can hold any part of an object,
//   - environment variables (env, envFrom and the like),
//   - and what sanitizeString finds in the remaining strings and in the keys.
//
// It is stricter than redactValues, which walks an object under a credential
// key as usual: the content here was written by hand, not by an API. And it
// always leaves a marker, so that nothing disappears without a trace.
func sanitizeMap(m map[string]interface{}) map[string]interface{} {
	redactPair := isJSONPatchOperation(m) || isCredentialPair(m)
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys) // so that keys that become the same are numbered the same way every time

	out := make(map[string]interface{}, len(m))
	repeats := map[string]int{}
	for _, key := range keys {
		child := m[key]
		switch {
		case holdsEnvVars(key, child):
			child = withheldValue
		case namesCredential(key) && !isTokenCount(key, child),
			redactPair && slices.Contains(pairValueKeys, strings.ToLower(key)):
			child = redactAll(child)
		default:
			child = sanitizeNode(child)
		}
		clean := sanitizeKey(key)
		for _, taken := out[clean]; taken; _, taken = out[clean] {
			base := sanitizeKey(key)
			if repeats[base] == 0 {
				repeats[base] = 1
			}
			repeats[base]++
			clean = fmt.Sprintf("%s#%d", base, repeats[base])
		}
		out[clean] = child
	}
	return out
}

// redactAll replaces what is under a credential's key as a whole, names of nested
// keys included. A boolean, null or empty string says whether something is set,
// not what it is.
func redactAll(v interface{}) interface{} {
	switch t := v.(type) {
	case bool, nil:
		return t
	case string:
		if t == "" {
			return t
		}
	}
	return redactedValue
}

// isTokenCount keeps numbers such as maxTokens and tokensPerSecond, by which
// model servers are scaled.
func isTokenCount(key string, v interface{}) bool {
	switch v.(type) {
	case int, int64, uint64, float64:
		return strings.Contains(strings.ToLower(key), "tokens")
	}
	return false
}

func holdsEnvVars(key string, child interface{}) bool {
	if _, ok := envDerivedFields[key]; ok || isSparkEnvConfKey(key) {
		return true
	}
	if _, ok := envVarFields[key]; !ok {
		return false
	}
	switch c := child.(type) {
	case map[string]interface{}:
		return len(c) > 0
	case []interface{}:
		return len(c) > 0
	case string: // "production" is a name; a document in a string is not
		_, structured := parseStructured(c)
		return structured || isMultiLine(c)
	}
	return false
}

// pairNameKeys and pairValueKeys are the two halves of a setting written as a
// pair. The other fields stay: {name: password-reset, max: 12} is a queue.
var (
	pairNameKeys  = []string{"name", "key", "header", "field", "param", "parameter", "variable", "var", "property", "option"}
	pairValueKeys = []string{"value", "values", "val", "default", "defaultvalue", "content", "data"}
)

func isCredentialPair(m map[string]interface{}) bool {
	for key, child := range m {
		if name, ok := child.(string); ok && slices.Contains(pairNameKeys, strings.ToLower(key)) && namesCredential(name) {
			return true
		}
	}
	return false
}

// sanitizeKey redacts a map key: a URL can be one.
func sanitizeKey(key string) string {
	if isMultiLine(key) {
		return withheldValue
	}
	return redactInline(key)
}

func sanitizeNode(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		return sanitizeMap(t)
	case []interface{}:
		out := make([]interface{}, len(t))
		for i := range t {
			// ["--password", "x"]: a flag names the item after it.
			if i > 0 && isCredentialFlag(t[i-1]) {
				out[i] = redactAll(t[i])
				continue
			}
			out[i] = sanitizeNode(t[i])
		}
		return out
	case string:
		return sanitizeString(t)
	}
	return v
}

func isCredentialFlag(v interface{}) bool {
	s, ok := v.(string)
	return ok && strings.HasPrefix(s, "-") && !strings.ContainsAny(s, "= ") && namesCredential(s)
}

// sanitizeString applies to a nested string the rule a whole data key gets: a
// document inside a string is redacted as a document, and what cannot be
// checked is withheld.
func sanitizeString(s string) interface{} {
	if isMultiLine(s) || startsLikeDocument(s) {
		// "[INFO]" is YAML for a list of one word, but is not meant as one.
		if structured, ok := parseStructured(s); ok && !isOneWordList(structured) {
			return sanitizeNode(structured)
		}
	}
	if !isCheckable(s) {
		return withheldValue
	}
	return redactInline(s)
}

func startsLikeDocument(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[")
}

func isOneWordList(v interface{}) bool {
	list, ok := v.([]interface{})
	if !ok || len(list) != 1 {
		return false
	}
	_, isString := list[0].(string)
	return isString
}

// digestMark stands in for the @ of an image digest while userinfo is redacted.
const digestMark = "\x01"

var (
	imageDigest = regexp.MustCompile(`@(sha256:[0-9a-f]{64})`)
	// urlUserinfo runs to the last @ of the word: a password can hold / and @.
	// bareUserinfo is the same without a scheme: user:password@host.
	urlUserinfo  = regexp.MustCompile(`://[^\s\p{Z}]*@`)
	bareUserinfo = regexp.MustCompile(`[^\s\p{Z}:/@"',=]*:[^\s\p{Z}/@][^\s\p{Z}]*@`)
	// authScheme is an Authorization header's value.
	authScheme    = regexp.MustCompile(`(?i)\b(bearer|basic)[\s\p{Z}]+[A-Za-z0-9._~+/=\-]+`)
	lowercaseWord = regexp.MustCompile(`^[a-z\-]+[.]?$`)
	// knownTokens have a form of their own, whatever their name: AWS, GitHub,
	// GitLab, Slack and sk- API keys, and JWTs.
	knownTokens = regexp.MustCompile(`\b(?:(?:AKIA|ASIA)[A-Z0-9]{16}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_\w{16,}|` +
		`glpat-[\w\-]{16,}|xox[abeprs]-[\w\-]{8,}|sk-[\w\-]{16,}|eyJ[\w\-]{8,}\.[\w\-]+\.?[\w\-]*)`)

	// inlineKey is what a value can be assigned to: one or two words before = or
	// :, or a flag before a space.
	inlineKey = regexp.MustCompile(`((?:[\w.\-]+[ \t]+)?[\w.\-]+)["']?[\s\p{Z}]*[=:][\s\p{Z}]*|(?:^|[\s\p{Z}])(--?[\w.\-]+)[\s\p{Z}]+`)
	// nextAssignment is where an unquoted value ends: before another key=value
	// or a flag. A password can hold spaces and punctuation, so anything less
	// certain stays part of the value.
	nextAssignment = regexp.MustCompile(`[&;,][\s\p{Z}]*[\w. \-]+=|[\s\p{Z}]+[\w.\-]+[\s\p{Z}]*[=:]|[\s\p{Z}]+-|;[\s\p{Z}]*$`)
)

// redactInline redacts, in one line of text, the user and password of URLs and
// addresses, authorization headers, tokens of a known form, and the value of
// every assignment to a name that says it is a credential.
func redactInline(s string) string {
	s = imageDigest.ReplaceAllString(s, digestMark+"$1")
	s = urlUserinfo.ReplaceAllLiteralString(s, "://"+redactedValue+"@")
	s = bareUserinfo.ReplaceAllLiteralString(s, redactedValue+"@")
	s = strings.ReplaceAll(s, digestMark, "@")
	s = authScheme.ReplaceAllStringFunc(s, func(match string) string {
		end := strings.IndexFunc(match, unicode.IsSpace)
		scheme, value := match[:end], strings.TrimSpace(match[end:])
		if strings.EqualFold(scheme, "basic") && lowercaseWord.MatchString(value) {
			return match // two words, such as "basic autoscaling"
		}
		return scheme + " " + redactedValue
	})
	s = knownTokens.ReplaceAllLiteralString(s, redactedValue)
	return redactAssignments(s)
}

func redactAssignments(s string) string {
	var out strings.Builder
	rest := s
	for {
		loc := inlineKey.FindStringSubmatchIndex(rest)
		if loc == nil {
			out.WriteString(rest)
			return out.String()
		}
		start, end := loc[2], loc[3]
		if start < 0 {
			start, end = loc[4], loc[5]
		}
		name := rest[start:end]
		if !namesCredential(name) {
			// A flag's value may itself start with the next key.
			next := loc[1]
			if loc[2] < 0 {
				next = loc[5]
			}
			out.WriteString(rest[:next])
			rest = rest[next:]
			continue
		}
		out.WriteString(rest[:loc[1]])
		rest = rest[loc[1]:]
		if rest == "" {
			return out.String()
		}
		out.WriteString(redactedValue)
		rest = rest[credentialLength(name, rest):]
	}
}

// credentialLength is how much of s, which starts with the credential called
// name, belongs to it. When in doubt, more.
func credentialLength(name, s string) int {
	if lower := strings.ToLower(name); strings.HasSuffix(lower, "cookie") || strings.HasSuffix(lower, "authorization") {
		return len(s) // a header's value is the rest of the line
	}
	if quote := s[0]; quote == '"' || quote == '\'' {
		if end := strings.LastIndexByte(s, quote); end > 0 {
			return end + 1
		}
		return len(s)
	}
	if next := nextAssignment.FindStringIndex(s); next != nil && next[0] > 0 {
		return next[0]
	}
	return len(s)
}

// marshalCustomConfigMap is the exact JSON that is sent.
func marshalCustomConfigMap(payload CustomConfigMapPayload) (json.RawMessage, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, errors.New("encoding the sanitized ConfigMap failed")
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

// withheldKeys lists the keys whose content was not sent, for logs.
func withheldKeys(payload CustomConfigMapPayload) []string {
	var out []string
	for _, key := range payload.Keys {
		if key.Status != CustomConfigMapKeySent {
			out = append(out, key.Key+": "+string(key.Status))
		}
	}
	return slices.Clip(out)
}
