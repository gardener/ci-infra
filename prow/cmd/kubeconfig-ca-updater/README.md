# kubeconfig-ca-updater

`kubeconfig-ca-updater` keeps the inline certificate authority of kubeconfig secrets up to date.

A kubeconfig cluster entry can reference the API server CA in two ways:

- `certificate-authority` — a path to a CA file. The file is maintained outside the kubeconfig
  (e.g. mounted from the service account), so the controller leaves these entries untouched.
- `certificate-authority-data` — the CA embedded inline. When the target cluster rotates its CA,
  this value goes stale and the kubeconfig eventually fails to authenticate the API server.

The controller refreshes only the inline `certificate-authority-data` of the kubeconfig secrets it
is configured to watch.

## How it works

For every configured secret the controller:

1. Reads the secret from its own (in-cluster) client and parses each data key as a kubeconfig.
2. For every cluster entry that uses inline `certificate-authority-data`, it builds a client from a
   context that references that cluster — i.e. using the kubeconfig's **own** credentials and
   current CA — and reads the cluster CA from the `kube-root-ca.crt` ConfigMap. That ConfigMap is
   published into every namespace by kube-controller-manager; reading it from `kube-public` needs no
   permissions beyond reading a ConfigMap.
3. If the fetched CA differs from the inline one, it **verifies** the new CA by issuing a request
   with it before persisting. Because the controller updates the very kubeconfig it authenticates
   with, this ensures a bad CA can never lock it out. During a rotation the ConfigMap contains the
   union of the old and new CA, so the verification with the refreshed bundle succeeds.
4. Writes the updated kubeconfig back to the secret (unless `--dry-run`).

## Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--kubeconfig-secret` | — | `namespace/name` of a kubeconfig secret to reconcile. Repeatable, at least one required. |
| `--kubeconfig` | — | Path to a kubeconfig for the management cluster. Defaults to in-cluster, or `$KUBECONFIG` / `~/.kube/config`. |
| `--ca-configmap-namespace` | `kube-public` | Namespace of the CA ConfigMap on the target clusters. |
| `--ca-configmap-name` | `kube-root-ca.crt` | Name of the CA ConfigMap on the target clusters. |
| `--ca-configmap-key` | `ca.crt` | Key in the CA ConfigMap holding the PEM-encoded CA. |
| `--sync-period` | `5m` | Interval between reconciliations, and the timeout bounding each reconciliation pass. `0` reconciles once and exits. |
| `--cluster-timeout` | `1m` | Timeout for the calls to a single target cluster, so an unresponsive one does not delay the others. |
| `--leader-election` | `true` | Run leader election so only one replica reconciles at a time. Independent of `--dry-run`. |
| `--dry-run` | `true` | Read the secrets and log intended changes without writing. |

Instrumentation/health flags are also available.

## Deployment

See `deploy/prow/kubeconfig-ca-updater_*.yaml`. The controller only needs `get`/`update` on the
specific secrets it reconciles (scoped via `resourceNames`) and a Lease for leader election. Set one
`--kubeconfig-secret` per secret to keep up to date, and add a matching `resourceName` to the Role
for each.

> The controller authenticates to each target cluster with the credentials from the kubeconfig
> itself. If a kubeconfig user references a `tokenFile` (or a client-certificate file), that file
> must be present in the controller pod at the same path — e.g. by projecting the same
> ServiceAccount token the credential points to.

On every target cluster the controller's identity must be allowed to `get` the CA ConfigMap. For
the prow-build cluster this is provided by `deploy/build-cluster-roles` (a Role +
RoleBinding in `kube-public` for the user
`prow-trusted:system:serviceaccount:prow:kubeconfig-ca-updater`), applied via
`clusters/prow-build/build-cluster-roles-kustomization.yaml`.
