# Component-scoped vSphere credentials and permission checks

The vSphere Problem Detector validates vCenter privileges so that a cluster
does not silently lose access to the operations it performs. It supports the two
credential models delivered by the installer:

- **Global** (`platform.vsphere.credentialType: global`, the default): every
  component uses the same vCenter account.
- **Component-scoped** (`platform.vsphere.credentialType: component-scoped`): the
  installer delivers a dedicated, least-privilege account to each component.

A cluster with component-scoped credentials must not be validated against the
combined installer matrix: the detector does not need, and must not have, the
provisioning or storage-account privileges. Validating the detector's own
restricted session against that matrix produced permanent, false permission
warnings.

## How the credential mode is detected

The `Infrastructure` resource does not carry `credentialType` (it is an
install-config-only field). The detector therefore infers the mode from the
credential Secrets:

| Account | Secret |
| --- | --- |
| vSphere Problem Detector (the detector's own account) | `openshift-cluster-storage-operator/vsphere-cloud-credentials` |
| `machineManagement` | `openshift-machine-api/vsphere-cloud-credentials` |
| `machineConfigOperator` | `openshift-machine-config-operator/vsphere-cloud-credentials` |
| `storage` | `openshift-cluster-csi-drivers/vmware-vsphere-cloud-credentials` |

With global credentials the Cloud Credential Operator copies the same account
into every component Secret, so the usernames are equal. Component-scoped
clusters deliver a distinct username per Secret.

The mode is evaluated **per vCenter**, so an inconsistent multi-vCenter cluster
is validated one vCenter at a time:

- A vCenter with no component Secrets, or where every component Secret holds
  the detector's account, keeps the legacy global behavior.
- If any component Secret holds a different account for a vCenter, that vCenter
  is treated as component-scoped and every available account is validated
  separately. A vCenter with only one of the Secrets present is also
  component-scoped; the missing account's checks report that its credentials
  are not available.
- A Secret with the detector's username and valid non-empty values does not by
  itself enable component-scoped mode; Secret count alone is not a trigger.
  Component-scoped mode requires a different username or a malformed Secret.
- A component Secret that lacks a vCenter username or password key is a mode
  trigger even when every readable username matches the detector's account:
  the vCenter is treated as component-scoped so the owning check reports the
  malformed Secret, and the combined global permission checks are skipped.
  Completely empty username and password values are different: they are treated
  as absent and do not trigger component-scoped mode.

A component Secret that is present but cannot be authenticated is reported as a
failure of the check that owns that account; it does not abort the remaining
checks. The `machineConfigOperator` account is optional: clusters whose
installer did not deliver it are not reported, while a delivered account is
validated against the Machine Config Operator boot image controller matrix.

## Which account each check validates

| Check | Account validated |
| --- | --- |
| `CheckAccountPermissions` (detector self-check) | `vsphereProblemDetector` |
| `CheckAccountPermissions` (machine management topology) | `machineManagement` |
| `CheckAccountPermissions` (Machine Config Operator topology) | `machineConfigOperator` |
| `CheckAccountPermissions` (storage topology) | `storage` |
| `CheckComputeClusterPermissions` (node check) | `machineManagement` |
| `CheckResourcePoolPermissions` (node check) | `machineManagement` |
| `CheckDefaultDatastore`, `CheckStorageClasses` (datastore privilege checks) | `storage` |
| All other diagnostics (`CheckTaskPermissions`, `CheckFolderPermissions`, `CheckZoneTags`, `CheckHostGroups`, `CheckInfraConfig`, `CheckDatacenterConsistency`, …) | `vsphereProblemDetector` |

In global mode all of the above continue to use the detector's account and the
combined privilege matrix, exactly as before.

Failures are attributed to the account, the vCenter and the object, for example:

```
machineManagement account on vCenter vc.example.com: missing privileges for compute cluster /DC0/host/DC0_C0: Resource.AssignVMToPool
storage account on vCenter vc.example.com: missing privileges for datastore LocalDS_0: Datastore.FileManagement
```

## Privilege matrices

The matrices are mirrored from the installer, which is the source of truth and
validates them at install time:

- `openshift/installer/pkg/asset/installconfig/vsphere/permissions.go`
  (`componentPermissions`)
- `openshift/installer/docs/user/vsphere/component-privileges.md`

When the installer matrix changes, update `componentPermissions` in
`pkg/check/permissions.go` as well. The detector validates the same object
scopes as the installer: the vCenter root folder, the datacenter or the
pre-existing VM folder, the datastore, the compute cluster, the resource pool
and the storage folder.

When a failure domain has no pre-existing VM folder, the installer creates the
folder and the storage account's disk privileges (`VirtualMachine.Config.AddExistingDisk`,
`VirtualMachine.Config.AddRemoveDevice`) are granted on the datacenter with
propagation. In that case the detector validates those privileges on the
datacenter instead of the folder.

HostGroup failure domains additionally require `Host.Inventory.EditCluster` on
the compute cluster for the `machineManagement` account, because that account
reconfigures the cluster to create and update the VM groups that implement the
zone. The privilege is checked whether or not the failure domain uses a custom
resource pool, mirroring the installer's conditional matrix extension.
