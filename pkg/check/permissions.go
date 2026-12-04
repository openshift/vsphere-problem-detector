package check

import (
	"context"
	"fmt"

	ocpv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/vsphere-problem-detector/pkg/log"
	"github.com/pkg/errors"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/types"
)

const root = "/..."

// formatPath is a helper function that appends "/..." to enable recursive
// find in a root object. For details, see the introduction at:
// https://godoc.org/github.com/vmware/govmomi/find
func formatPath(rootObject string) string {
	return fmt.Sprintf("%s/...", rootObject)
}

//go:generate mockgen -source=./permissions.go -destination=./mock/authmanager_generated.go -package=mock

// AuthManager defines an interface to an implementation of the AuthorizationManager to facilitate mocking
type AuthManager interface {
	FetchUserPrivilegeOnEntities(ctx context.Context, entities []types.ManagedObjectReference, userName string) ([]types.UserPrivilegeResult, error)
}

// CredentialMode describes how vCenter credentials are delivered to the
// components of the cluster.
type CredentialMode string

const (
	// CredentialModeGlobal uses a single vCenter account for every component.
	CredentialModeGlobal CredentialMode = "global"
	// CredentialModeComponentScoped delivers a dedicated least-privilege
	// vCenter account to each component.
	CredentialModeComponentScoped CredentialMode = "component-scoped"
)

// ComponentAccount identifies an in-cluster vSphere consumer that can have its
// own vCenter account when the cluster uses component-scoped credentials.
type ComponentAccount string

const (
	// AccountMachineManagement is used by the Machine API and CAPV to
	// provision and manage VMs.
	AccountMachineManagement ComponentAccount = "machineManagement"
	// AccountMachineConfigOperator is used by the Machine Config Operator boot
	// image controller to import and swap the vSphere templates for
	// MachineSets.
	AccountMachineConfigOperator ComponentAccount = "machineConfigOperator"
	// AccountStorage is used by the vSphere CSI driver for storage operations.
	AccountStorage ComponentAccount = "storage"
	// AccountVSphereProblemDetector is the detector's own account. It only has
	// read visibility and datastore browsing privileges.
	AccountVSphereProblemDetector ComponentAccount = "vsphereProblemDetector"
)

// ComponentAccountCredentials is the resolved identity of a component account.
type ComponentAccountCredentials struct {
	Username    string
	AuthManager AuthManager
	// GovmomiClient is the session used to resolve the account. The operator
	// logs it out when the checks finish.
	GovmomiClient *govmomi.Client
	// Err records a failure to connect with or resolve the account. When set,
	// privilege checks report it instead of querying vCenter.
	Err error
}

// permissionGroup is the group of permissions needed by cluster creation, operation, or teardown.
type permissionGroup string

// permissionGroupDefinition defines a group of permissions and a related human friendly description
type permissionGroupDefinition struct {
	/* Permissions array of privileges which correlate with the privileges listed in docs */
	Permissions []string
	/* Description friendly description of privilege group */
	Description string
}

var (
	permissionVcenter      permissionGroup = "vcenter"
	permissionCluster      permissionGroup = "cluster"
	permissionPortgroup    permissionGroup = "portgroup"
	permissionDatacenter   permissionGroup = "datacenter"
	permissionDatastore    permissionGroup = "datastore"
	permissionFolder       permissionGroup = "folder"
	permissionResourcePool permissionGroup = "resourcepool"
)
var permissions = map[permissionGroup][]string{
	// Base set of permissions required for cluster creation
	permissionVcenter: {
		"Cns.Searchable",
		"InventoryService.Tagging.AttachTag",
		"InventoryService.Tagging.CreateCategory",
		"InventoryService.Tagging.CreateTag",
		"InventoryService.Tagging.DeleteCategory",
		"InventoryService.Tagging.DeleteTag",
		"InventoryService.Tagging.EditCategory",
		"InventoryService.Tagging.EditTag",
		"Sessions.ValidateSession",
		"StorageProfile.Update",
		"StorageProfile.View",
	},
	permissionCluster: {
		"Resource.AssignVMToPool",
		"VApp.AssignResourcePool",
		"VApp.Import",
		"VirtualMachine.Config.AddNewDisk",
	},
	permissionPortgroup: {
		"Network.Assign",
	},
	permissionFolder: {
		"Resource.AssignVMToPool",
		"VApp.Import",
		"VirtualMachine.Config.AddExistingDisk",
		"VirtualMachine.Config.AddNewDisk",
		"VirtualMachine.Config.AddRemoveDevice",
		"VirtualMachine.Config.AdvancedConfig",
		"VirtualMachine.Config.Annotation",
		"VirtualMachine.Config.CPUCount",
		"VirtualMachine.Config.DiskExtend",
		"VirtualMachine.Config.DiskLease",
		"VirtualMachine.Config.EditDevice",
		"VirtualMachine.Config.Memory",
		"VirtualMachine.Config.RemoveDisk",
		"VirtualMachine.Config.Rename",
		"VirtualMachine.Config.ResetGuestInfo",
		"VirtualMachine.Config.Resource",
		"VirtualMachine.Config.Settings",
		"VirtualMachine.Config.UpgradeVirtualHardware",
		"VirtualMachine.Interact.GuestControl",
		"VirtualMachine.Interact.PowerOff",
		"VirtualMachine.Interact.PowerOn",
		"VirtualMachine.Interact.Reset",
		"VirtualMachine.Inventory.Create",
		"VirtualMachine.Inventory.CreateFromExisting",
		"VirtualMachine.Inventory.Delete",
		"VirtualMachine.Provisioning.Clone",
		"VirtualMachine.Provisioning.MarkAsTemplate",
		"VirtualMachine.Provisioning.DeployTemplate",
	},
	permissionDatacenter: {
		"System.Read",
	},
	permissionDatastore: {
		"Datastore.AllocateSpace",
		"Datastore.Browse",
		"Datastore.FileManagement",
		"InventoryService.Tagging.ObjectAttachable",
	},
	permissionResourcePool: {
		"Resource.AssignVMToPool",
		"VApp.AssignResourcePool",
		"VApp.Import",
		"VirtualMachine.Config.AddNewDisk",
	},
}

// componentPermissions mirrors the installer's component-scoped privilege
// matrices, defined in openshift/installer pkg/asset/installconfig/vsphere/permissions.go
// (componentPermissions). The installer is the source of truth and validates
// these matrices at install time; keep the two definitions in sync.
//
// In global-credential clusters every component uses the combined `permissions`
// matrix above. In component-scoped clusters each account is validated against
// its own matrix so that a correctly scoped cluster does not report privileges
// the detector itself must not hold.
var componentPermissions = map[ComponentAccount]map[permissionGroup][]string{
	// The detector only performs read-only diagnostics: it needs read
	// visibility to discover inventory and browse datastores.
	AccountVSphereProblemDetector: {
		permissionVcenter: {
			"System.Read",
			"StorageProfile.View",
		},
		permissionDatastore: {
			"Datastore.Browse",
		},
	},
	// The machine management account provisions and manages VMs through the
	// Machine API/CAPV. It mirrors the installer's
	// machineManagementPermissions(false), which is the legacy combined matrix
	// (openshift/installer pkg/asset/installconfig/vsphere/permissions.go).
	// Host.Inventory.EditCluster is added conditionally for HostGroup failure
	// domains; see vmGroupReconfigurationPrivilege.
	AccountMachineManagement: {
		permissionVcenter: {
			"Cns.Searchable",
			"InventoryService.Tagging.AttachTag",
			"InventoryService.Tagging.CreateCategory",
			"InventoryService.Tagging.CreateTag",
			"InventoryService.Tagging.DeleteCategory",
			"InventoryService.Tagging.DeleteTag",
			"InventoryService.Tagging.EditCategory",
			"InventoryService.Tagging.EditTag",
			"Sessions.ValidateSession",
			"StorageProfile.Update",
			"StorageProfile.View",
		},
		permissionCluster: {
			"Resource.AssignVMToPool",
			"VApp.AssignResourcePool",
			"VApp.Import",
			"VirtualMachine.Config.AddNewDisk",
		},
		permissionPortgroup: {
			"Network.Assign",
		},
		permissionFolder: {
			"Resource.AssignVMToPool",
			"VApp.Import",
			"VirtualMachine.Config.AddExistingDisk",
			"VirtualMachine.Config.AddNewDisk",
			"VirtualMachine.Config.AddRemoveDevice",
			"VirtualMachine.Config.AdvancedConfig",
			"VirtualMachine.Config.Annotation",
			"VirtualMachine.Config.CPUCount",
			"VirtualMachine.Config.DiskExtend",
			"VirtualMachine.Config.DiskLease",
			"VirtualMachine.Config.EditDevice",
			"VirtualMachine.Config.Memory",
			"VirtualMachine.Config.RemoveDisk",
			"VirtualMachine.Config.Rename",
			"VirtualMachine.Config.ResetGuestInfo",
			"VirtualMachine.Config.Resource",
			"VirtualMachine.Config.Settings",
			"VirtualMachine.Config.UpgradeVirtualHardware",
			"VirtualMachine.Interact.GuestControl",
			"VirtualMachine.Interact.PowerOff",
			"VirtualMachine.Interact.PowerOn",
			"VirtualMachine.Interact.Reset",
			"VirtualMachine.Inventory.Create",
			"VirtualMachine.Inventory.CreateFromExisting",
			"VirtualMachine.Inventory.Delete",
			"VirtualMachine.Provisioning.Clone",
			"VirtualMachine.Provisioning.MarkAsTemplate",
			"VirtualMachine.Provisioning.DeployTemplate",
			"InventoryService.Tagging.ObjectAttachable",
		},
		permissionDatacenter: {
			"Resource.AssignVMToPool",
			"VApp.Import",
			"VirtualMachine.Config.AddExistingDisk",
			"VirtualMachine.Config.AddNewDisk",
			"VirtualMachine.Config.AddRemoveDevice",
			"VirtualMachine.Config.AdvancedConfig",
			"VirtualMachine.Config.Annotation",
			"VirtualMachine.Config.CPUCount",
			"VirtualMachine.Config.DiskExtend",
			"VirtualMachine.Config.DiskLease",
			"VirtualMachine.Config.EditDevice",
			"VirtualMachine.Config.Memory",
			"VirtualMachine.Config.RemoveDisk",
			"VirtualMachine.Config.Rename",
			"VirtualMachine.Config.ResetGuestInfo",
			"VirtualMachine.Config.Resource",
			"VirtualMachine.Config.Settings",
			"VirtualMachine.Config.UpgradeVirtualHardware",
			"VirtualMachine.Interact.GuestControl",
			"VirtualMachine.Interact.PowerOff",
			"VirtualMachine.Interact.PowerOn",
			"VirtualMachine.Interact.Reset",
			"VirtualMachine.Inventory.Create",
			"VirtualMachine.Inventory.CreateFromExisting",
			"VirtualMachine.Inventory.Delete",
			"VirtualMachine.Provisioning.Clone",
			"VirtualMachine.Provisioning.DeployTemplate",
			"VirtualMachine.Provisioning.MarkAsTemplate",
			"Folder.Create",
			"Folder.Delete",
			"InventoryService.Tagging.ObjectAttachable",
		},
		permissionDatastore: {
			"Datastore.AllocateSpace",
			"Datastore.Browse",
			"Datastore.FileManagement",
			"InventoryService.Tagging.ObjectAttachable",
		},
		permissionResourcePool: {
			"Resource.AssignVMToPool",
			"VApp.AssignResourcePool",
			"VApp.Import",
			"VirtualMachine.Config.AddNewDisk",
		},
	},
	// The Machine Config Operator's boot image controller imports and swaps
	// vSphere templates for Machine API MachineSets: it reads inventory, imports
	// an OVA, sets boot options, marks the VM as a template, renames it, attaches
	// tags and destroys the previous template.
	AccountMachineConfigOperator: {
		permissionVcenter: {
			"InventoryService.Tagging.AttachTag",
			"Sessions.ValidateSession",
		},
		permissionFolder: {
			"InventoryService.Tagging.ObjectAttachable",
			"Resource.AssignVMToPool",
			"VApp.Import",
			// ImportVApp defers to CreateVM_Task, which requires
			// Config.AddNewDisk when the import creates new virtual disks.
			"VirtualMachine.Config.AddNewDisk",
			"VirtualMachine.Config.Rename",
			"VirtualMachine.Config.Settings",
			"VirtualMachine.Inventory.Create",
			"VirtualMachine.Inventory.Delete",
			"VirtualMachine.Provisioning.MarkAsTemplate",
		},
		permissionDatacenter: {
			"InventoryService.Tagging.ObjectAttachable",
			"Resource.AssignVMToPool",
			"VApp.Import",
			"VirtualMachine.Config.AddNewDisk",
			"VirtualMachine.Config.Rename",
			"VirtualMachine.Config.Settings",
			"VirtualMachine.Inventory.Create",
			"VirtualMachine.Inventory.Delete",
			"VirtualMachine.Provisioning.MarkAsTemplate",
		},
		permissionResourcePool: {
			"Resource.AssignVMToPool",
			"VApp.Import",
			"VirtualMachine.Config.AddNewDisk",
		},
		permissionDatastore: {
			"Datastore.AllocateSpace",
			"Datastore.Browse",
			"Datastore.FileManagement",
		},
	},
	// The storage account is used by the vSphere CSI driver.
	AccountStorage: {
		permissionVcenter: {
			"Cns.Searchable",
			"StorageProfile.View",
		},
		permissionDatastore: {
			"Datastore.FileManagement",
			"System.Read",
		},
		permissionCluster: {
			"Host.Config.Storage",
		},
		permissionFolder: {
			"VirtualMachine.Config.AddExistingDisk",
			"VirtualMachine.Config.AddRemoveDevice",
		},
	},
}

func (vc *VCenter) componentScoped() bool {
	return vc.CredentialMode == CredentialModeComponentScoped
}

// componentAccountSecrets documents where each component's vCenter account is
// delivered. It is used only to make privilege failures say which credential to
// fix; keep it in sync with the operator's componentCredentialRefs.
var componentAccountSecrets = map[ComponentAccount]string{
	AccountMachineManagement:      "openshift-machine-api/vsphere-cloud-credentials",
	AccountMachineConfigOperator:  "openshift-machine-config-operator/vsphere-cloud-credentials",
	AccountStorage:                "openshift-cluster-csi-drivers/vmware-vsphere-cloud-credentials",
	AccountVSphereProblemDetector: "openshift-cluster-storage-operator/vsphere-cloud-credentials",
}

func accountSecret(account ComponentAccount) string {
	if secret, ok := componentAccountSecrets[account]; ok {
		return secret
	}
	return "unknown secret"
}

// accountDescription identifies an account, its vSphere user and the Secret it
// came from, so that a privilege failure says exactly which credential to fix.
func accountDescription(vCenter *VCenter, account ComponentAccount, username string) string {
	if username == "" {
		username = "unknown"
	}
	return fmt.Sprintf("%s account (user %q, secret %s) on vCenter %s", account, username, accountSecret(account), vCenter.VCenterName)
}

// accountAccess returns the username and AuthManager for an account. The
// detector's own account is always available; the other accounts must have
// been resolved by the operator from their component Secrets.
func accountAccess(vCenter *VCenter, account ComponentAccount) (string, AuthManager, error) {
	if account == AccountVSphereProblemDetector {
		return vCenter.Username, vCenter.AuthManager, nil
	}
	creds := vCenter.ComponentCredentials[account]
	if creds == nil {
		return "", nil, fmt.Errorf("unable to validate %s account on vCenter %s: expected credentials in secret %s were not found", account, vCenter.VCenterName, accountSecret(account))
	}
	if creds.Err != nil {
		return "", nil, fmt.Errorf("unable to validate %s account (secret %s) on vCenter %s: %v", account, accountSecret(account), vCenter.VCenterName, creds.Err)
	}
	if creds.Username == "" || creds.AuthManager == nil {
		return "", nil, fmt.Errorf("unable to validate %s account on vCenter %s: credentials in secret %s are incomplete", account, vCenter.VCenterName, accountSecret(account))
	}
	return creds.Username, creds.AuthManager, nil
}

// checkComponentPrivileges validates that the given component account holds the
// privileges of group on mo. Failures name the account, the vCenter and the
// object so that the finding is attributed to the owning component.
func checkComponentPrivileges(ctx *CheckContext, vCenter *VCenter, account ComponentAccount, mo types.ManagedObjectReference, group permissionGroup, object string) error {
	groups, ok := componentPermissions[account]
	if !ok {
		return fmt.Errorf("no privilege matrix defined for account %q", account)
	}
	required, ok := groups[group]
	if !ok {
		// A missing group would silently validate nothing; make the typo
		// visible instead.
		return fmt.Errorf("no %q privilege group defined for account %q", group, account)
	}
	return checkAccountPrivileges(ctx, vCenter, account, mo, required, object)
}

// checkAccountPrivileges validates that the component account holds required on
// mo. It is used for groups whose privilege list depends on the topology, such
// as Host.Inventory.EditCluster for HostGroup failure domains.
func checkAccountPrivileges(ctx *CheckContext, vCenter *VCenter, account ComponentAccount, mo types.ManagedObjectReference, required []string, object string) error {
	if len(required) == 0 {
		return nil
	}
	username, authManager, err := accountAccess(vCenter, account)
	if err != nil {
		return err
	}
	if err := comparePrivileges(ctx.Context, username, mo, authManager, required); err != nil {
		return fmt.Errorf("%s: missing privileges for %s: %s", accountDescription(vCenter, account, username), object, err.Error())
	}
	return nil
}

// vmGroupReconfigurationPrivilege is required on the compute cluster of a
// HostGroup failure domain: the machine management account reconfigures the
// cluster to create and update the VM groups that implement the zone. It is
// conditional, like the installer's componentPermissionMatrix extension, and is
// checked separately because the privilege list depends on the failure domain.
const vmGroupReconfigurationPrivilege = "Host.Inventory.EditCluster"

// isHostGroupFailureDomain reports whether the failure domain uses the HostGroup
// zone type.
func isHostGroupFailureDomain(fd ocpv1.VSpherePlatformFailureDomainSpec) bool {
	return fd.ZoneAffinity != nil && fd.ZoneAffinity.Type == ocpv1.HostGroupFailureDomainZone
}

func comparePrivileges(ctx context.Context, username string, mo types.ManagedObjectReference, authManager AuthManager, required []string) error {
	derived, err := authManager.FetchUserPrivilegeOnEntities(ctx, []types.ManagedObjectReference{mo}, username)
	if err != nil {
		return errors.Wrap(err, "unable to retrieve privileges")
	}
	var missingPrivileges = ""
	for _, neededPrivilege := range required {
		var hasPrivilege = false
		for _, userPrivilege := range derived {
			for _, assignedPrivilege := range userPrivilege.Privileges {
				if assignedPrivilege == neededPrivilege {
					hasPrivilege = true
					break
				}
			}
		}
		if hasPrivilege == false {
			if missingPrivileges != "" {
				missingPrivileges = missingPrivileges + ", "
			}
			missingPrivileges = missingPrivileges + neededPrivilege
		}
	}
	if missingPrivileges != "" {
		return errors.Errorf("%s", missingPrivileges)
	}
	return nil
}

func checkDatacenterPrivileges(ctx *CheckContext, vCenter *VCenter, dataCenterName string) error {
	matchingDC, err := getDatacenter(ctx, vCenter, dataCenterName)
	if err != nil {
		log.Logf("error getting datacenter %s: %v", dataCenterName, err)
		return err
	}
	if err := comparePrivileges(ctx.Context, vCenter.Username, matchingDC.Reference(), vCenter.AuthManager, permissions[permissionDatacenter]); err != nil {
		return fmt.Errorf("%s: missing privileges for datacenter %s: %s", accountDescription(vCenter, AccountVSphereProblemDetector, vCenter.Username), dataCenterName, err.Error())
	}
	return nil
}

func checkFolderPrivileges(ctx *CheckContext, vCenter *VCenter, folderPath string, group permissionGroup) error {
	finder := find.NewFinder(vCenter.VMClient)
	folder, err := getFolderReference(ctx.Context, folderPath, finder)
	if err != nil {
		log.Logf("error getting folder %s: %v", folderPath, err)
		return err
	}
	if err := comparePrivileges(ctx.Context, vCenter.Username, folder.Reference(), vCenter.AuthManager, permissions[group]); err != nil {
		return fmt.Errorf("%s: missing privileges for %s: %s", accountDescription(vCenter, AccountVSphereProblemDetector, vCenter.Username), group, err.Error())
	}
	return nil
}

func checkDatastorePrivileges(ctx *CheckContext, vCenter *VCenter, dataStoreName string, dsRef types.ManagedObjectReference) error {
	if vCenter.componentScoped() {
		// Datastore operations are owned by the storage account. Checking the
		// detector's own account here would report the storage account's
		// provisioning privileges as missing from the detector.
		return checkComponentPrivileges(ctx, vCenter, AccountStorage, dsRef, permissionDatastore, fmt.Sprintf("datastore %s", dataStoreName))
	}
	if err := comparePrivileges(ctx.Context, vCenter.Username, dsRef, vCenter.AuthManager, permissions[permissionDatastore]); err != nil { //
		return fmt.Errorf("%s: missing privileges for datastore %s: %s", accountDescription(vCenter, AccountVSphereProblemDetector, vCenter.Username), dataStoreName, err.Error())
	}
	return nil
}

func getFolderReference(ctx context.Context, path string, finder *find.Finder) (*types.ManagedObjectReference, error) {
	folderObj, err := finder.Folder(ctx, path)
	if err != nil {
		return nil, errors.Wrapf(err, "specified folder not found")
	}
	ref := folderObj.Reference()
	return &ref, nil
}

// CheckAccountPermissions will attempt to validate that the necessary credentials are held by the account performing the
// installation. each group of privileges will be checked for missing privileges.
//
// With global credentials every component shares the detector's account and the
// combined installer/operation matrix is validated against it. With
// component-scoped credentials each account is validated against the matrix of
// the component that owns it: the detector's own read-only account, the machine
// management account and the storage account.
func CheckAccountPermissions(ctx *CheckContext) error {
	var errs []error

	for _, fd := range ctx.PlatformSpec.FailureDomains {
		vCenter := ctx.VCenters[fd.Server]
		if vCenter == nil {
			return fmt.Errorf("unable to check permissions.  vCenter %v not found", fd.Server)
		}

		// The credential mode is evaluated per vCenter so that an inconsistent
		// multi-vCenter cluster does not validate a global-credential vCenter
		// against component matrices (or vice versa).
		var err error
		if vCenter.componentScoped() {
			err = checkComponentScopedFailureDomain(ctx, vCenter, fd)
		} else {
			err = checkGlobalFailureDomain(ctx, vCenter, fd)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}

	return joinErrList(errs)
}

func checkGlobalFailureDomain(ctx *CheckContext, vCenter *VCenter, fd ocpv1.VSpherePlatformFailureDomainSpec) error {
	var errs []error

	matchingDC, err := getDatacenter(ctx, vCenter, fd.Topology.Datacenter)
	if err != nil {
		return err
	}

	ds, err := getDataStoreByName(ctx, vCenter, fd.Topology.Datastore, matchingDC)
	if err != nil {
		errs = append(errs, err)
	}

	if ds != nil {
		err = checkDatastorePrivileges(ctx, vCenter, fd.Topology.Datastore, ds.Reference())
		if err != nil {
			errs = append(errs, err)
		}
	}

	err = checkDatacenterPrivileges(ctx, vCenter, fd.Topology.Datacenter)
	if err != nil {
		errs = append(errs, err)
	}

	err = checkFolderPrivileges(ctx, vCenter, "/", permissionVcenter)
	if err != nil {
		errs = append(errs, err)
	}

	if fd.Topology.Folder != "" {
		err = checkFolderPrivileges(ctx, vCenter, fd.Topology.Folder, permissionFolder)
		if err != nil {
			errs = append(errs, err)
		}
	}

	return joinErrList(errs)
}

func checkComponentScopedFailureDomain(ctx *CheckContext, vCenter *VCenter, fd ocpv1.VSpherePlatformFailureDomainSpec) error {
	var errs []error

	matchingDC, err := getDatacenter(ctx, vCenter, fd.Topology.Datacenter)
	if err != nil {
		return err
	}

	objects, objectErrs := getFailureDomainObjects(ctx, vCenter, fd, matchingDC)
	errs = append(errs, objectErrs...)

	errs = append(errs,
		checkDetectorAccountPermissions(ctx, vCenter, fd, objects),
		checkMachineManagementPermissions(ctx, vCenter, fd, matchingDC, objects),
		checkMachineConfigOperatorPermissions(ctx, vCenter, fd, matchingDC, objects),
		checkStoragePermissions(ctx, vCenter, fd, matchingDC, objects),
	)

	return joinErrList(errs)
}

// failureDomainObjects are the vSphere objects a failure domain privilege check
// needs. Missing objects are nil; the caller reports the lookup errors.
type failureDomainObjects struct {
	datastore    *object.Datastore
	rootFolder   *object.Folder
	folder       *object.Folder
	cluster      *object.ClusterComputeResource
	resourcePool *object.ResourcePool
}

func getFailureDomainObjects(ctx *CheckContext, vCenter *VCenter, fd ocpv1.VSpherePlatformFailureDomainSpec, matchingDC *object.Datacenter) (failureDomainObjects, []error) {
	var objects failureDomainObjects
	var errs []error

	ds, err := getDataStoreByName(ctx, vCenter, fd.Topology.Datastore, matchingDC)
	if err != nil {
		errs = append(errs, err)
	}
	objects.datastore = ds

	finder := find.NewFinder(vCenter.VMClient)
	finder.SetDatacenter(matchingDC)

	rootFolder, err := finder.Folder(ctx.Context, "/")
	if err != nil {
		errs = append(errs, fmt.Errorf("unable to find root folder on vCenter %s: %v", vCenter.VCenterName, err))
	}
	objects.rootFolder = rootFolder

	if fd.Topology.Folder != "" {
		folder, err := finder.Folder(ctx.Context, fd.Topology.Folder)
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to find folder %s on vCenter %s: %v", fd.Topology.Folder, vCenter.VCenterName, err))
		}
		objects.folder = folder
	}

	if fd.Topology.ComputeCluster != "" {
		cluster, err := getClusterComputeResource(ctx, vCenter, fd.Topology.ComputeCluster, matchingDC)
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to find compute cluster %s on vCenter %s: %v", fd.Topology.ComputeCluster, vCenter.VCenterName, err))
		}
		objects.cluster = cluster
	}

	if fd.Topology.ResourcePool != "" {
		resourcePool, err := finder.ResourcePool(ctx.Context, fd.Topology.ResourcePool)
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to find resource pool %s on vCenter %s: %v", fd.Topology.ResourcePool, vCenter.VCenterName, err))
		}
		objects.resourcePool = resourcePool
	}

	return objects, errs
}

// checkDetectorAccountPermissions validates the privileges the detector itself
// uses to run its read-only diagnostics.
func checkDetectorAccountPermissions(ctx *CheckContext, vCenter *VCenter, fd ocpv1.VSpherePlatformFailureDomainSpec, objects failureDomainObjects) error {
	var errs []error
	if objects.rootFolder != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountVSphereProblemDetector, objects.rootFolder.Reference(), permissionVcenter, "vCenter root folder"); err != nil {
			errs = append(errs, err)
		}
	}
	if objects.datastore != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountVSphereProblemDetector, objects.datastore.Reference(), permissionDatastore, fmt.Sprintf("datastore %s", fd.Topology.Datastore)); err != nil {
			errs = append(errs, err)
		}
	}
	return joinErrList(errs)
}

// checkMachineManagementPermissions validates the privileges used to provision
// and manage VMs with the machine management account.
func checkMachineManagementPermissions(ctx *CheckContext, vCenter *VCenter, fd ocpv1.VSpherePlatformFailureDomainSpec, matchingDC *object.Datacenter, objects failureDomainObjects) error {
	// Report an unavailable account once instead of for every object.
	if _, _, err := accountAccess(vCenter, AccountMachineManagement); err != nil {
		return err
	}

	var errs []error
	if objects.rootFolder != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineManagement, objects.rootFolder.Reference(), permissionVcenter, "vCenter root folder"); err != nil {
			errs = append(errs, err)
		}
	}

	if fd.Topology.Folder != "" {
		if objects.folder != nil {
			if err := checkComponentPrivileges(ctx, vCenter, AccountMachineManagement, objects.folder.Reference(), permissionFolder, fmt.Sprintf("folder %s", fd.Topology.Folder)); err != nil {
				errs = append(errs, err)
			}
		}
	} else {
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineManagement, matchingDC.Reference(), permissionDatacenter, fmt.Sprintf("datacenter %s", fd.Topology.Datacenter)); err != nil {
			errs = append(errs, err)
		}
	}

	if objects.datastore != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineManagement, objects.datastore.Reference(), permissionDatastore, fmt.Sprintf("datastore %s", fd.Topology.Datastore)); err != nil {
			errs = append(errs, err)
		}
	}

	// A custom resource pool moves the placement privileges to the pool; a
	// HostGroup failure domain still reconfigures the cluster to manage its VM
	// groups.
	hostGroup := isHostGroupFailureDomain(fd)
	if objects.cluster != nil {
		if fd.Topology.ResourcePool == "" {
			required := append([]string(nil), componentPermissions[AccountMachineManagement][permissionCluster]...)
			if hostGroup {
				required = append(required, vmGroupReconfigurationPrivilege)
			}
			if err := checkAccountPrivileges(ctx, vCenter, AccountMachineManagement, objects.cluster.Reference(), required, fmt.Sprintf("compute cluster %s", fd.Topology.ComputeCluster)); err != nil {
				errs = append(errs, err)
			}
		} else if hostGroup {
			if err := checkAccountPrivileges(ctx, vCenter, AccountMachineManagement, objects.cluster.Reference(), []string{vmGroupReconfigurationPrivilege}, fmt.Sprintf("compute cluster %s VM group reconfiguration", fd.Topology.ComputeCluster)); err != nil {
				errs = append(errs, err)
			}
		}
	}

	if objects.resourcePool != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineManagement, objects.resourcePool.Reference(), permissionResourcePool, fmt.Sprintf("resource pool %s", fd.Topology.ResourcePool)); err != nil {
			errs = append(errs, err)
		}
	}
	return joinErrList(errs)
}

// checkMachineConfigOperatorPermissions validates the privileges used by the
// Machine Config Operator boot image controller. The account is optional:
// clusters installed before it got a component-scoped credential do not deliver
// it, and there is nothing to validate in that case.
func checkMachineConfigOperatorPermissions(ctx *CheckContext, vCenter *VCenter, fd ocpv1.VSpherePlatformFailureDomainSpec, matchingDC *object.Datacenter, objects failureDomainObjects) error {
	if vCenter.ComponentCredentials[AccountMachineConfigOperator] == nil {
		return nil
	}
	// Report an unavailable account once instead of for every object.
	if _, _, err := accountAccess(vCenter, AccountMachineConfigOperator); err != nil {
		return err
	}

	var errs []error
	if objects.rootFolder != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineConfigOperator, objects.rootFolder.Reference(), permissionVcenter, "vCenter root folder"); err != nil {
			errs = append(errs, err)
		}
	}

	if fd.Topology.Folder != "" {
		if objects.folder != nil {
			if err := checkComponentPrivileges(ctx, vCenter, AccountMachineConfigOperator, objects.folder.Reference(), permissionFolder, fmt.Sprintf("folder %s", fd.Topology.Folder)); err != nil {
				errs = append(errs, err)
			}
		}
	} else {
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineConfigOperator, matchingDC.Reference(), permissionDatacenter, fmt.Sprintf("datacenter %s", fd.Topology.Datacenter)); err != nil {
			errs = append(errs, err)
		}
	}

	if objects.datastore != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineConfigOperator, objects.datastore.Reference(), permissionDatastore, fmt.Sprintf("datastore %s", fd.Topology.Datastore)); err != nil {
			errs = append(errs, err)
		}
	}

	if objects.resourcePool != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineConfigOperator, objects.resourcePool.Reference(), permissionResourcePool, fmt.Sprintf("resource pool %s", fd.Topology.ResourcePool)); err != nil {
			errs = append(errs, err)
		}
	} else if objects.cluster != nil {
		// Without a custom pool, the boot image controller imports into the
		// compute cluster's default resource pool. The installer does not check
		// it (it looks for a cluster group the MCO matrix does not have), but
		// the MCO needs the resource-pool privileges there too.
		defaultPool, err := objects.cluster.ResourcePool(ctx.Context)
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to find default resource pool for compute cluster %s on vCenter %s: %v", fd.Topology.ComputeCluster, vCenter.VCenterName, err))
		} else if err := checkComponentPrivileges(ctx, vCenter, AccountMachineConfigOperator, defaultPool.Reference(), permissionResourcePool, fmt.Sprintf("default resource pool of compute cluster %s", fd.Topology.ComputeCluster)); err != nil {
			errs = append(errs, err)
		}
	}
	return joinErrList(errs)
}

// checkStoragePermissions validates the privileges used by the storage account.
func checkStoragePermissions(ctx *CheckContext, vCenter *VCenter, fd ocpv1.VSpherePlatformFailureDomainSpec, matchingDC *object.Datacenter, objects failureDomainObjects) error {
	// Report an unavailable account once instead of for every object.
	if _, _, err := accountAccess(vCenter, AccountStorage); err != nil {
		return err
	}

	var errs []error
	if objects.rootFolder != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountStorage, objects.rootFolder.Reference(), permissionVcenter, "vCenter root folder"); err != nil {
			errs = append(errs, err)
		}
	}

	if objects.datastore != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountStorage, objects.datastore.Reference(), permissionDatastore, fmt.Sprintf("datastore %s", fd.Topology.Datastore)); err != nil {
			errs = append(errs, err)
		}
	}

	if objects.cluster != nil {
		if err := checkComponentPrivileges(ctx, vCenter, AccountStorage, objects.cluster.Reference(), permissionCluster, fmt.Sprintf("compute cluster %s", fd.Topology.ComputeCluster)); err != nil {
			errs = append(errs, err)
		}
	}

	// The storage account needs the VM disk privileges on the node VMs. When a
	// pre-existing folder is configured the role lives there; otherwise the
	// installer creates the folder and the role is granted on the datacenter
	// with propagation.
	if fd.Topology.Folder != "" {
		if objects.folder != nil {
			if err := checkComponentPrivileges(ctx, vCenter, AccountStorage, objects.folder.Reference(), permissionFolder, fmt.Sprintf("folder %s", fd.Topology.Folder)); err != nil {
				errs = append(errs, err)
			}
		}
	} else {
		if err := checkComponentPrivileges(ctx, vCenter, AccountStorage, matchingDC.Reference(), permissionFolder, fmt.Sprintf("datacenter %s", fd.Topology.Datacenter)); err != nil {
			errs = append(errs, err)
		}
	}
	return joinErrList(errs)
}

// joinErrList joins a list of errors, ignoring nils.
func joinErrList(errs []error) error {
	var nonNil []error
	for _, err := range errs {
		if err != nil {
			nonNil = append(nonNil, err)
		}
	}
	if len(nonNil) == 0 {
		return nil
	}
	return join(nonNil)
}
