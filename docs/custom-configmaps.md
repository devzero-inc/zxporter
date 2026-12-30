# Custom ConfigMaps

zxporter can send ConfigMaps you choose to DevZero, for example the settings of
an in-house autoscaler. This is off by default: with no rules, zxporter gets no
extra permissions and reads and sends nothing extra.

## Turn it on

Add rules to the zxporter chart values:

```yaml
zxporter:
  customConfigMaps:
    - namespaces: [team-a]
      namePattern: "*-autoscaler-config"
      dataKeys: [config.yaml] # optional
```

| Field | Meaning |
|---|---|
| `namespaces` | Where to look. A listed namespace must exist, or the Helm install fails |
| `namespacePattern` | Look in namespaces whose name matches this glob, including ones created later. Grants access to the whole cluster, see below |
| `allNamespaces: true` | Look in the whole cluster |
| `names` | Exact names. Not combined with the next two |
| `matchLabels` | ConfigMaps with all of these labels |
| `namePattern` | A glob: `*` is any text, `?` any one character. With `matchLabels`, both must match |
| `dataKeys` | Send only these data keys. Without it, every key is sent |

Each rule sets exactly one of `namespaces`, `namespacePattern` and
`allNamespaces`.

If several rules select one ConfigMap, the keys they allow add up. This is a Helm
chart setting only: the kubectl install has no equivalent.

## What zxporter may read

The chart adds `get`, `list` and `watch` on ConfigMaps, in roles named
`devzero-zxporter-custom-configmaps`. It never adds a write or access to Secrets.

| Rule | Access granted |
|---|---|
| `namespaces` with `names` | Only ConfigMaps with these names, in these namespaces |
| `namespaces` with `matchLabels` or `namePattern` | **Every** ConfigMap in these namespaces |
| `allNamespaces` or `namespacePattern`, with `names` | ConfigMaps with these names, in any namespace |
| `allNamespaces` or `namespacePattern`, with `matchLabels` or `namePattern` | **Every** ConfigMap in the cluster |

Kubernetes cannot limit access by label, name pattern or namespace pattern, so
zxporter can be *allowed* to read more than it does. It lists names and labels,
and fetches the content of matching ConfigMaps only. Judge the setting by what it
allows.

**`namespacePattern` narrows what is collected, not what zxporter may read.** To
limit access to some namespaces, list them in `namespaces`.

## What is sent

The name, namespace, UID, labels and creation time, and the selected data keys.
Annotations are never sent. Before anything leaves the cluster:

- A YAML or JSON value is sent as data, without comments. These are replaced with
  `[REDACTED]`: everything under a key whose name suggests a credential (such as
  `password`, `db_pass`, `token`, `secret`, `apiKey`), the value of a pair such as
  `{name: DB_PASSWORD, value: x}`, the user and password in a URL, authorization
  headers and cookies, tokens with a well-known form (AWS, GitHub, GitLab, Slack,
  `sk-` keys, JWTs), the value after a flag such as `--password`, and
  `password=...` style assignments inside text. When it is unclear where a
  credential ends, the rest of the line goes too. Numbers under names such as
  `maxTokens` are kept. Environment variables (anything under `env` or
  `envFrom`) are replaced with `[WITHHELD]`.
- A single line of plain text is sent with the same redaction.
- Several lines of any other text, such as a `.properties` file, a script or a
  certificate, are withheld, because zxporter cannot tell which part is a
  credential. So is a single line that mentions a credential inside brackets or
  markup and does not parse. Inside a YAML or JSON value they become `[WITHHELD]`.
- Binary data and data keys that are named like a credential are withheld.
- YAML that has the same key twice is withheld.
- If the selected keys add up to more than 512 KiB, all of them are withheld.

**Redaction goes by names and shapes, so it can miss a credential**, for example
under an unusual name or in `curl -u user:password`. Check that the ConfigMaps you select hold none, or limit the rule
with `dataKeys`.

ConfigMaps in zxporter's own namespace, and any that hold a `CLUSTER_TOKEN` or
`PAT_TOKEN`, are never collected.

## Preview it

This prints exactly what would be sent, and contacts neither the cluster nor
DevZero:

```bash
kubectl get configmap -n team-a my-autoscaler-config -o yaml > configmap.yaml

docker run --rm --network none -v "$PWD:/work:ro" <zxporter image> \
  custom-configmap-dry-run --rules /work/values.yaml --configmap /work/configmap.yaml
```

`--rules` takes your Helm values file, or a file with only the list of rules. If
zxporter does not run in `devzero-system`, add `--zxporter-namespace`.

## Turn it off

Remove the rules and upgrade the release. Helm removes the roles and zxporter
stops collecting. DevZero deletes a ConfigMap's content as soon as zxporter
reports it deleted or no longer selected, and any content that has not been
reported for 72 hours.

## If a ConfigMap does not show up

Look for `custom-configmap-collector` in the zxporter log
(`zxporter.logLevel: info`):

| Log | Cause |
|---|---|
| No such lines | There are no rules |
| `Invalid CUSTOM_CONFIGMAPS` | The rules could not be read, so none are used |
| `Cannot watch ConfigMaps`, `forbidden: true` | The roles are missing: apply the rules with a Helm upgrade |
| `ConfigMap keys withheld` | It was sent, without the listed keys |
| `Starting custom ConfigMap collector` only | No ConfigMap matches; try the preview |

A change can take up to 15 minutes to be sent.
