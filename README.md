<div align="center">

# 🥒 pickle

**Your cluster, preserved in a jar.**

Pickle watches every object in your cluster and keeps a clean, re-appliable copy of it in Git.

[![CI](https://github.com/hatam-abolghasemi/pickle/actions/workflows/ci.yml/badge.svg)](https://github.com/hatam-abolghasemi/pickle/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.26-00ADD8?logo=go&logoColor=white)
![RBAC](https://img.shields.io/badge/RBAC-read--only-success)
![License](https://img.shields.io/badge/license-Apache%202.0-blue)

</div>

## Why

GitOps tells the cluster what to be. Nothing tells Git what the cluster *actually is*.

A 3 AM `kubectl edit`, twelve Helm defaults nobody wrote down, a webhook an operator created: when the cluster is gone, so are they. Pickle keeps all of it as plain YAML you can read, diff, review and `kubectl apply`.

## What you get

```text
stg/
├── _cluster-id.txt
├── _cluster/
│   ├── namespace-payments.yaml
│   └── storageclass-ceph-rbd.yaml
└── payments/
    ├── _secrets-referenced.txt
    ├── configmap-payments-config.yaml
    └── deployment-payments-api.yaml
```

Each file is stripped of runtime noise and says who touched it last:

```yaml
# last-manager: kubectl-edit (Update)
# last-changed: 2026-10-14T03:12:41Z
# argocd-app: payments-api
apiVersion: apps/v1
kind: Deployment
...
```

A `kubectl-edit` on an Argo-managed object is a hotfix, and now you have receipts:

```text
[stg] 1 added, 1 modified
A payments/configmap-hotfix-whitelist.yaml  [kubectl-client-side-apply]
M payments/deployment-payments-api.yaml     [kubectl-edit]
```

When the change came from a sync, the header also names who started it. Pickle works with [Argo CD](https://argo-cd.readthedocs.io/) and with [tiphys](https://github.com/ravanbod/tiphys), the access portal developers use to sync Argo CD applications without cluster or Argo CD credentials of their own:

```yaml
# last-manager: argocd-controller (Apply)
# last-changed: 2026-11-15T09:00:10Z
# argocd-app: payments-api
# argocd-initiated-by: sara (tiphys)
```

A sync from Argo CD itself shows the Argo CD user, or `automated` for auto-sync and self-heal. Without either, pickle just leaves the line out. Details: [docs/how-it-works.md](docs/how-it-works.md#header).

## How it works

```mermaid
flowchart LR
    API[(Kubernetes API)] -- watch, read-only --> P[🥒 pickle]
    P -- commit when changes settle --> GIT[(Git)]
    GIT -. restore day .-> NEW[(new cluster)]
```

One watch per resource type, plus a slow, rate-limited backfill of what already exists. Nothing polls: commits happen when changes settle, and new CRDs are picked up the moment they appear. Status updates never cause commits, deletions are mirrored, and several clusters can share one branch. Noisy types like `IPAMBlock` can be excluded with `PICKLE_EXCLUDE`. Details: [docs/how-it-works.md](docs/how-it-works.md).

## Quick start

Create a deploy key and add `pickle_deploy_key.pub` to your repo with **write** access:

```bash
ssh-keygen -t ed25519 -N '' -C pickle -f pickle_deploy_key
```

```bash
ssh-keyscan gitlab.example.com > known_hosts
```

### Helm

```bash
helm install pickle oci://ghcr.io/hatam-abolghasemi/charts/pickle -n pickle --create-namespace --set cluster=stg --set git.url=git@gitlab.example.com:devops/cluster-state.git --set-file git.sshPrivateKey=./pickle_deploy_key --set-file git.knownHosts=./known_hosts
```

This installs the newest release. Add `--version X.Y.Z` to pin one from the [changelog](CHANGELOG.md).

### Plain manifests

Set `PICKLE_CLUSTER` and `PICKLE_GIT_URL` in [`k8s/configmap.yaml`](k8s/configmap.yaml). [`k8s/deployment.yaml`](k8s/deployment.yaml) uses the `latest` image; replace it with a version from the [changelog](CHANGELOG.md) to pin one. Then:

```bash
sudo kubectl apply -f k8s/namespace.yaml
```

```bash
sudo kubectl -n pickle create secret generic pickle-git --from-file=ssh-privatekey=./pickle_deploy_key --from-file=known_hosts=./known_hosts
```

```bash
sudo kubectl apply -f k8s/
```

Before Kubernetes 1.30, delete the two `k8s/validatingadmissionpolicy*.yaml` files first; that API isn't there yet.

### Watch the jar fill up

```bash
sudo kubectl -n pickle logs -f deploy/pickle
```

### Upgrade

Keep your settings in a values file per cluster, like [`helm/values-sample.yaml`](helm/values-sample.yaml), say `values-stg.yaml`. If it sets `image.tag`, change it to the new version from the [changelog](CHANGELOG.md) first. Then, if the chart manages the `pickle-git` Secret, pass its files again, every time (leave out the last two if you don't use [encrypted Secret values](docs/security.md#encrypted-values)):

```bash
helm upgrade pickle oci://ghcr.io/hatam-abolghasemi/charts/pickle -n pickle -f values-stg.yaml --set-file git.sshPrivateKey=./pickle_deploy_key --set-file git.knownHosts=./known_hosts --set-file secrets.fingerprintKey=./fingerprint_key --set-file secrets.encryptionCert=$HOME/.config/pickle/pickle.crt
```

With `git.existingSecret` in the values file, the Secret is yours and stays as it is, so the values file is all it takes:

```bash
helm upgrade pickle oci://ghcr.io/hatam-abolghasemi/charts/pickle -n pickle -f values-stg.yaml
```

Check the new version is running:

```bash
sudo kubectl -n pickle logs deploy/pickle | grep "pickle starting"
```

Which files to keep, and where: [security](docs/security.md#keep-these-files-safe). Decrypting Secrets from the jar: [restore](docs/restore.md).

## Security

Pickle can read everything and write nothing. Secret values become `****` in memory before anything touches disk, or, if you opt in, are encrypted to your own certificate, so you can restore them from the repo with `pickle decrypt` or plain OpenSSL. Anything it can't read is listed in `_unreadable.txt`, so nothing is missed silently. Details: [docs/security.md](docs/security.md).

## Docs

- [How it works](docs/how-it-works.md)
- [Configuration](docs/configuration.md)
- [Security](docs/security.md)
- [Operations](docs/operations.md), with a [Grafana dashboard](dashboards/pickle.json)
- [Restore](docs/restore.md)
- [Comparison with Velero and others](docs/comparison.md)

## Build

```bash
go -C app test ./...
```

```bash
docker build -t ghcr.io/hatam-abolghasemi/pickle:dev app/
```

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Security issues: [SECURITY.md](SECURITY.md).

## License

[Apache 2.0](LICENSE). Release notes: [CHANGELOG.md](CHANGELOG.md).
