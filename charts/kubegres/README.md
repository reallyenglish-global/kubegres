# Kubegres Helm chart

This chart installs the Kubegres operator and the `Kubegres`,
`MaintenanceOperation`, and `MajorUpgrade` CRDs in `kubegres.reactive-tech.io`.
It is maintained in the Kubegres repository so the chart, CRDs, RBAC, and controller
image can be reviewed and released together.

## Install

```sh
helm upgrade --install kubegres ./charts/kubegres \
  --namespace kubegres-system \
  --create-namespace
```

The default image is the fork-owned `ghcr.io/reallyenglish-global/kubegres:v1.22`.
Override it explicitly when installing another release:

```sh
helm upgrade --install kubegres ./charts/kubegres \
  --namespace kubegres-system --create-namespace \
  --set image.repository=ghcr.io/reallyenglish-global/kubegres \
  --set image.tag=v1.23
```

## CRD lifecycle

Helm installs the CRDs in `crds/` on a fresh install but does not upgrade or
delete them. For an existing installation, review the CRD changes and apply the
definitions from the same chart version before upgrading the operator:

```sh
kubectl apply --server-side -f ./charts/kubegres/crds/
```

Resolve any field-manager conflicts before proceeding; do not delete existing
CRDs to upgrade them. Wait for the CRDs to be established before creating
resources. Installing the operation CRDs registers their API types; it does not
enable execution. That depends on the capabilities of the operator image.

## Configuration

The main settings are available in `values.yaml`: controller image, resources,
metrics service, leader election, scheduling constraints, and security contexts.
The chart defaults to HTTPS metrics on port 8443, matching the repository's
Kustomize installation.
## MajorUpgrade preflight (off by default)

Enable only in a trusted, existing namespace by setting `majorUpgrade.enabled`
and `majorUpgrade.namespace` and retaining `leaderElection.enabled=true`. Use
an image with preflight support and upgrade the CRD separately before enabling.
See the [preflight scope and admission requirements](../../docs/postgres-major-upgrades.md).
