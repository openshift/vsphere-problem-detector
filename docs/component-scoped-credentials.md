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
is validated one vCenter at a time. A vCenter is component-scoped when at least
one of the following is true:

- a component Secret has a username different from the detector's own, or
- a component Secret exists but is malformed: it lacks the vCenter username or
  password key, or only one of the two is set.

Otherwise the vCenter keeps the legacy global behavior. That is the case when
no component Secret exists, when every component Secret holds the detector's
account with valid non-empty values, or when a component Secret is entirely
empty (an empty username/password pair is treated as absent). The number of
component Secrets alone is not a trigger; in particular, a single valid Secret
that holds the detector's account does not enable component-scoped mode.

When a vCenter is component-scoped, every available account is validated
separately. An account whose Secret is absent reports that its credentials are
not available, and the combined global permission checks are skipped. A
malformed Secret is reported by the check that owns that account even when every
readable username matches the detector's account.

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

Failures are attributed to the account, its vSphere user, the Secret it was read
from, the vCenter and the object, for example:

```
machineManagement account (user "machineManagement-ocp@vsphere.local", secret openshift-machine-api/vsphere-cloud-credentials) on vCenter vc.example.com: missing privileges for compute cluster /DC0/host/DC0_C0: Resource.AssignVMToPool
storage account (user "storage-ocp@vsphere.local", secret openshift-cluster-csi-drivers/vmware-vsphere-cloud-credentials) on vCenter vc.example.com: missing privileges for datastore LocalDS_0: Datastore.FileManagement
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

The `machineManagement` matrix follows the installer's narrowed
`componentMachineManagement` matrix, not the legacy combined matrix. It
includes `VirtualMachine.Config.Rename` because the Machine API sets
`Annotation` on its clone spec (CAPV does not), and it omits privileges that
MAO and CAPV do not exercise (`Config.AddExistingDisk`, `Config.DiskLease`,
`Config.ResetGuestInfo`, `Interact.GuestControl`, `Interact.Reset`).
`VirtualMachine.Config.Resource` is only needed when CAPV creates a machine
with PCI devices and is therefore not required by the installer's install-time
validation. The detector must use the same matrix as the installer release it
ships with; an older installer that validates the legacy combined matrix will
require the superset.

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
