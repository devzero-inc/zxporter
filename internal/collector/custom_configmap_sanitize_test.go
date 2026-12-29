package collector

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

const leak = "hunter2"

var digest = strings.Repeat("a", 64)

func sanitizeOne(t *testing.T, key, value string) (string, CustomConfigMapKeyStatus) {
	t.Helper()
	payload, err := SanitizeCustomConfigMap(configMap("x", "a", nil, map[string]string{key: value}), []string{key})
	require.NoError(t, err)
	require.Len(t, payload.Keys, 1)
	raw, err := marshalCustomConfigMap(payload)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), leak)
	sent, present := payload.Data[key]
	assert.Equal(t, payload.Keys[0].Status == CustomConfigMapKeySent, present, "content goes with status sent only")
	if !present {
		return "", payload.Keys[0].Status
	}
	out, err := json.Marshal(sent)
	require.NoError(t, err)
	return string(out), payload.Keys[0].Status
}

func TestSanitizeCustomConfigMap_Values(t *testing.T) {
	for name, tc := range map[string]struct {
		key, value string
		want       string // JSON of what is sent
	}{
		"a YAML object":              {"c", "queues:\n- name: a\n  min: 0\n  max: 12\n", `{"queues":[{"name":"a","min":0,"max":12}]}`},
		"a JSON list":                {"c", `[{"max": 3}]`, `[{"max":3}]`},
		"a large integer":            {"c", "id: 9007199254740993", `{"id":9007199254740993}`},
		"every YAML document":        {"c", "---\na: 1\n---\nb: 2\n", `[{"a":1},{"b":2}]`},
		"non-string keys":            {"c", "1: a\ntrue: b\n", `{"1":"a","true":"b"}`},
		"a number JSON cannot write": {"c", "a: .inf", `{"a":"+Inf"}`},
		"a plain value":              {"MAX_REPLICAS", "12", `"12"`},
		"an empty value":             {"c", "", `""`},
		"an empty credential":        {"password", "", `""`},
		"prose about a token":        {"c", "token refresh runs hourly", `"token refresh runs hourly"`},

		"a credential key":                    {"c", "db:\n  password: hunter2\n  port: 5432", `{"db":{"password":"[REDACTED]","port":5432}}`},
		"an object under a credential key":    {"c", "passwords: {hunter2: {ttl: 5}}\nmax: 3", `{"passwords":"[REDACTED]","max":3}`},
		"a list under a credential key":       {"c", "tokens: [hunter2, {a: hunter2}]", `{"tokens":"[REDACTED]"}`},
		"a flag under a credential key":       {"c", "useToken: true\npassword: null", `{"useToken":true,"password":null}`},
		"a name/value pair":                   {"c", "vars: [{name: DB_PASSWORD, value: hunter2}, {name: MODE, value: fast}]", `{"vars":[{"name":"DB_PASSWORD","value":"[REDACTED]"},{"name":"MODE","value":"fast"}]}`},
		"a key/value pair":                    {"c", "vars: [{key: api-key, value: hunter2}]", `{"vars":[{"key":"api-key","value":"[REDACTED]"}]}`},
		"a JSON patch":                        {"c", `[{"op": "add", "path": "/a", "value": {"x": "hunter2"}}]`, `[{"op":"add","path":"/a","value":"[REDACTED]"}]`},
		"environment variables":               {"c", "min: 1\nenv: [{name: A, value: hunter2}]", `{"min":1,"env":"[WITHHELD]"}`},
		"a URL's user and password":           {"c", "queue: amqp://bots:hunter2@mq:5672/v", `{"queue":"amqp://[REDACTED]@mq:5672/v"}`},
		"a URL in a plain value":              {"QUEUE", "amqp://bots:hunter2@mq/v", `"amqp://[REDACTED]@mq/v"`},
		"a URL parameter":                     {"c", "db: jdbc:postgresql://h/db?user=u&password=hunter2&ssl=true", `{"db":"jdbc:postgresql://h/db?user=u&password=[REDACTED]&ssl=true"}`},
		"a flag":                              {"c", "args: run --token=hunter2 --max 3", `{"args":"run --token=[REDACTED] --max 3"}`},
		"a flag with a space":                 {"ARGS", "--password hunter2 --max 3", `"--password [REDACTED] --max 3"`},
		"a quoted assignment":                 {"ARGS", `password="hunter2 hunter2" x=1`, `"password=[REDACTED] x=1"`},
		"an assignment after another":         {"ARGS", "a=b password=hunter2", `"a=b password=[REDACTED]"`},
		"an authorization header":             {"c", "header: Bearer hunter2hunter2", `{"header":"Bearer [REDACTED]"}`},
		"a JSON document in a string":         {"c", `inner: '{"password": "hunter2", "max": 3}'`, `{"inner":{"password":"[REDACTED]","max":3}}`},
		"a YAML document in a string":         {"c", "inner: |\n  password: hunter2\n  max: 3\n", `{"inner":{"password":"[REDACTED]","max":3}}`},
		"a string in brackets is no document": {"c", "level: '[INFO] x'", `{"level":"[INFO] x"}`},
		"a short name for a password":         {"c", "db_pass: hunter2\ndbPass: hunter2\nbypass: 1", `{"db_pass":"[REDACTED]","dbPass":"[REDACTED]","bypass":1}`},
		"keys of the cryptographic kind":      {"c", "client-key-data: hunter2\nencryptionKey: hunter2\nsigningKey: hunter2\nkey: queue", `{"client-key-data":"[REDACTED]","encryptionKey":"[REDACTED]","signingKey":"[REDACTED]","key":"queue"}`},
		"a key of two words":                  {"c", "API key: hunter2", `{"API key":"[REDACTED]"}`},
		"two words in text":                   {"NOTE", "use API key = hunter2", `"use API key = [REDACTED]"`},
		"a storage connection string":         {"ARGS", "AccountName=a;AccountKey=hunter2==;Suffix=core", `"AccountName=a;AccountKey=[REDACTED];Suffix=core"`},
		"a flag with a short name":            {"ARGS", "--pass hunter2 --max 3", `"--pass [REDACTED] --max 3"`},
		"every cookie":                        {"c", "h: ['Cookie: theme=x; session=hunter2']", `{"h":["Cookie: [REDACTED]"]}`},
		"env as a JSON string":                {"c", `env: '{"A": "hunter2"}'`, `{"env":"[WITHHELD]"}`},
		"env as a YAML string":                {"c", "env: |\n  A: hunter2\n", `{"env":"[WITHHELD]"}`},
		"env as a word":                       {"c", "env: production", `{"env":"production"}`},
		"an escaped quote":                    {"ARGS", `password="a\"hunter2" x=1`, `"password=[REDACTED] x=1"`},
		"an escaped space":                    {"ARGS", `--password a\ hunter2 --max 3`, `"--password [REDACTED] --max 3"`},
		"a quote in a URL password":           {"QUEUE", "amqp://bots:p'hunter2@mq/v", `"amqp://[REDACTED]@mq/v"`},
		"a password without a user":           {"HOST", ":hunter2@redis:6379", `"[REDACTED]@redis:6379"`},
		"credentials in an image reference":   {"IMAGE", "https://a:hunter2@r.io/app@sha256:" + digest, `"https://[REDACTED]@r.io/app@sha256:` + digest + `"`},
		"a short Basic value":                 {"c", "header: Basic aHUy", `{"header":"Basic [REDACTED]"}`},
		"a short Bearer value":                {"c", "header: Bearer x1", `{"header":"Bearer [REDACTED]"}`},
		"an escaped quote in a flag":          {"ARGS", `--password="prefix\"hunter2" --max=3`, `"--password=[REDACTED] --max=3"`},
		"a credential as a key":               {"c", "tokens: {hunter2: true}", `{"tokens":"[REDACTED]"}`},
		"a capitalized pair":                  {"c", "v: [{Name: DB_PASSWORD, Value: hunter2}]", `{"v":[{"Name":"DB_PASSWORD","Value":"[REDACTED]"}]}`},
		"a pair with a default":               {"c", "v: [{name: DB_PASSWORD, default: hunter2}]", `{"v":[{"name":"DB_PASSWORD","default":"[REDACTED]"}]}`},
		"a header pair":                       {"c", "v: [{header: X-Api-Key, value: hunter2}]", `{"v":[{"header":"X-Api-Key","value":"[REDACTED]"}]}`},
		"XML in one line":                     {"c", "x: <password>hunter2</password>", `{"x":"[WITHHELD]"}`},
		"a folded private key":                {"c", "k: >-\n  -----BEGIN PRIVATE KEY-----\n  hunter2\n", `{"k":"[WITHHELD]"}`},
		"a no-break space":                    {"ARGS", "password\u00a0=\u00a0hunter2", `"password\u00a0=\u00a0[REDACTED]"`},
		"well-known tokens":                   {"c", "a: ghp_hunter2hunter2hunter2\nb: xoxb-hunter2-1\nsk-live-hunter2hunter2: 1", `{"a":"[REDACTED]","b":"[REDACTED]","[REDACTED]":1}`},

		// What an autoscaler's settings hold must survive.
		"a queue named after passwords": {"c", "queues: [{name: password-reset, min: 0, max: 12}]", `{"queues":[{"name":"password-reset","min":0,"max":12}]}`},
		"token throughput":              {"c", "maxTokens: 4096\ntokensPerSecond: 1.5\ntokens: hunter2", `{"maxTokens":4096,"tokensPerSecond":1.5,"tokens":"[REDACTED]"}`},
		"a query on a token metric":     {"c", `q: 'sum(rate(generation_tokens_total{m="a"}[1m]))'`, `{"q":"sum(rate(generation_tokens_total{m=\"a\"}[1m]))"}`},
		"a mode called basic":           {"c", "mode: basic autoscaling", `{"mode":"basic autoscaling"}`},
		"images, sizes and SQS queues":  {"c", "image: r.io/a/b:v1\ncpu: 250m\nurl: https://sqs.eu-west-1.amazonaws.com/1/q", `{"image":"r.io/a/b:v1","cpu":"250m","url":"https://sqs.eu-west-1.amazonaws.com/1/q"}`},

		"a flag and its value as list items":    {"c", `args: ["--password", "hunter2", "--max", "3"]`, `{"args":["--password","[REDACTED]","--max","3"]}`},
		"a URL as a map key":                    {"c", `"amqp://bots:hunter2@mq/v": {max: 3}`, `{"amqp://[REDACTED]@mq/v":{"max":3}}`},
		"two URLs that redact to one key":       {"c", `{"amqp://a:hunter2@mq": 1, "amqp://b:hunter2@mq": 2}`, `{"amqp://[REDACTED]@mq":1,"amqp://[REDACTED]@mq#2":2}`},
		"a one-line YAML document":              {"c", "inner: '{password: {db: hunter2}, max: 3}'", `{"inner":{"password":"[REDACTED]","max":3}}`},
		"a one-line YAML list":                  {"c", "inner: '[--password, hunter2]'", `{"inner":["--password","[REDACTED]"]}`},
		"one word in brackets":                  {"c", "level: '[INFO]'", `{"level":"[INFO]"}`},
		"broken JSON inside a string":           {"c", `inner: '{"password": "hunter2", '`, `{"inner":"[WITHHELD]"}`},
		"a password with a comma":               {"ARGS", "password=hun,hunter2", `"password=[REDACTED]"`},
		"a password with spaces":                {"c", "note: 'password: my hunter2'", `{"note":"password: [REDACTED]"}`},
		"a password with an ampersand":          {"ARGS", "password=a&hunter2", `"password=[REDACTED]"`},
		"a connection string":                   {"ARGS", "Server=db;Password=hunter2;Port=1", `"Server=db;Password=[REDACTED];Port=1"`},
		"a comma-separated list of options":     {"ARGS", "password=hunter2,max=3", `"password=[REDACTED],max=3"`},
		"a URL password with a slash":           {"c", "q: amqp://bots:hun/hunter2@mq/v", `{"q":"amqp://[REDACTED]@mq/v"}`},
		"a URL password with an at sign":        {"c", "q: amqp://bots:p@hunter2@mq/v", `{"q":"amqp://[REDACTED]@mq/v"}`},
		"user and password without a URL":       {"HOST", "bots:hunter2@mq:5672", `"[REDACTED]@mq:5672"`},
		"an image digest":                       {"IMAGE", "app:v1@sha256:" + digest, `"app:v1@sha256:` + digest + `"`},
		"a NUL, which jsonb cannot hold":        {"c", `sep: "a\0b"`, `{"sep":"a\ufffdb"}`},
		"a NUL in a plain value":                {"SEP", "a\x00b", `"a\ufffdb"`},
		"settings under a key named env":        {"env", "prod: {max: 5}", `"[WITHHELD]"`},
		"env in a document in a string":         {"c", "inner: |\n  max: 3\n  env: {A: hunter2}\n", `{"inner":{"max":3,"env":"[WITHHELD]"}}`},
		"a script in a string is not checkable": {"c", "run: |\n  export X=1\n  curl -u me hunter2\nmax: 3\n", `{"max":3,"run":"[WITHHELD]"}`},
	} {
		t.Run(name, func(t *testing.T) {
			got, status := sanitizeOne(t, tc.key, tc.value)
			assert.Equal(t, CustomConfigMapKeySent, status)
			assert.JSONEq(t, tc.want, got)
			if strings.Contains(tc.want, "9007199254740993") { // JSONEq compares float64s
				assert.Contains(t, got, "9007199254740993")
			}
		})
	}
}

// One anchor used twice: redacting it under password must not redact the other
// use, and must not be undone by it.
func TestSanitizeCustomConfigMap_AnchorsAreIndependent(t *testing.T) {
	payload, err := SanitizeCustomConfigMap(
		configMap("x", "a", nil, map[string]string{"c": "a: &a {v: fast}\npassword: *a\n"}), []string{"c"})
	require.NoError(t, err)
	assert.Equal(t, map[string]interface{}{
		"a": map[string]interface{}{"v": "fast"}, "password": redactedValue,
	}, payload.Data["c"])
}

func TestSanitizeCustomConfigMap_Withholds(t *testing.T) {
	for name, tc := range map[string]struct {
		key, value string
		want       CustomConfigMapKeyStatus
	}{
		"properties":                              {"app.properties", "a=1\npass=hunter2\n", CustomConfigMapKeyUnparseable},
		"a private key":                           {"tls.txt", "-----BEGIN KEY-----\nhunter2\n-----END KEY-----\n", CustomConfigMapKeyUnparseable},
		"YAML that does not parse":                {"c", "a: [\npassword: hunter2", CustomConfigMapKeyUnparseable},
		"a valid document, then text":             {"c", "a: 1\n---\nhunter2\nmore\n", CustomConfigMapKeyUnparseable},
		"a plain credential":                      {"DB_PASSWORD", "hunter2", CustomConfigMapKeyCredential},
		"a multi-line credential":                 {"secret.txt", "hunter2\nhunter2", CustomConfigMapKeyCredential},
		"JSON with a duplicate key":               {"c", `{"passwords":["hunter2"],"a":1,"a":2}`, CustomConfigMapKeyUnparseable},
		"an object under a credential's data key": {"credentials.yaml", "user: hunter2", CustomConfigMapKeyCredential},
		"two keys that read the same":             {"c", "1: hunter2\n1.0: b", CustomConfigMapKeyUnparseable},
		"over the size cap":                       {"c", "a: " + strings.Repeat("x", maxCustomConfigMapBytes), CustomConfigMapKeyTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			_, status := sanitizeOne(t, tc.key, tc.value)
			assert.Equal(t, tc.want, status)
		})
	}
}

func TestSanitizeCustomConfigMap_LeavesOutWhatIsNotAllowed(t *testing.T) {
	cm := configMap("x", "a", map[string]string{"app": "bots", "api-token": leak, "pass": ""}, map[string]string{"c": "max: 3", "notes": leak})
	cm.UID = "uid-1"
	cm.BinaryData = map[string][]byte{"blob": []byte(leak)}
	cm.Annotations = map[string]string{corev1.LastAppliedConfigAnnotation: leak}

	payload, err := SanitizeCustomConfigMap(cm, []string{"blob", "c"})
	require.NoError(t, err)
	raw, err := marshalCustomConfigMap(payload)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"uid": "uid-1", "namespace": "x", "name": "a", "labels": {"app": "bots", "api-token": "[REDACTED]", "pass": ""},
		"data": {"c": {"max": 3}},
		"keys": [{"key": "blob", "status": "binary"}, {"key": "c", "status": "sent"}]
	}`, string(raw))
}

// zxporter must not stall on a value built to be expensive.
func TestSanitizeCustomConfigMap_BoundsTheWork(t *testing.T) {
	var collidingKeys strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&collidingKeys, "a:%d@h: 1\n", i)
	}
	for name, value := range map[string]string{
		"keys that all redact to one":  collidingKeys.String(),
		"an anchor used 400 times":     "a: &a [" + strings.Repeat("xxxxxxxx,", 50000) + "x]\nb: [" + strings.Repeat("*a,", 400) + "*a]",
		"one long line of assignments": strings.Repeat("password=a ", 45000),
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			_, err := SanitizeCustomConfigMap(configMap("x", "a", nil, map[string]string{"c": value}), []string{"c"})
			require.NoError(t, err)
			assert.Less(t, time.Since(start), 5*time.Second)
		})
	}
}
