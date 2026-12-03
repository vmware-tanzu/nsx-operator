# NSX Operator

## Overview

An operator for leveraging NSX network resources to manage networking for Kubernetes cluster.

## Getting Started

Build nsx-operator with the following command:

```
make all
```

## Documentation

Right now nsx-operator supports SecurityPolicy CRD reconciling, check out
[Security Policy](docs/security-policy.md) document for details.

### Upgrading Supervisors with legacy NSXServiceAccount names

Before upgrading, record the original NSX cluster name for each account that uses a legacy name. Restore needs this mapping if both its NSX Principal Identity and Cluster Control Plane are lost.

1. List the accounts and their UIDs with `kubectl get nsxserviceaccounts -A -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid,CLUSTER:.status.clusterName`.
2. Verify the original name against the NSX Cluster Control Plane ID or Principal Identity node ID bearing the matching `nsx-op/nsx_service_account_uid` tag. Use the Principal Identity name when its node ID is empty.
3. Add one entry per legacy account to the operator INI configuration for that Supervisor, using the Kubernetes UID as the key. Preserve this configuration with the Supervisor backups and ensure the upgraded operator loads it before restore.

```ini
[nsx_service_account_legacy_names]
c3c41180-9162-4253-8e3e-6bb06afb76ad = supervisor-legacy-account
```

## License

This repository is available under the [Apache 2.0 license](LICENSE).

NetworkResourceTransition API documentation and installation notes are available
in [Network resource transitions](docs/network-resource-transition.md).

## Supervisor network migration

The optional migration container and framework are described in
[Supervisor network migration](docs/supervisor-network-migration-operator.md).
