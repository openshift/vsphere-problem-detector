package check

import (
	"context"
	"errors"
	"testing"

	ocpv1 "github.com/openshift/api/config/v1"
	"github.com/stretchr/testify/assert"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vim25/mo"
	vim25types "github.com/vmware/govmomi/vim25/types"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"

	"github.com/openshift/vsphere-problem-detector/pkg/check/mock"
	"github.com/openshift/vsphere-problem-detector/pkg/testlib"
)

func getAuthManagerWithValidPrivileges(ctx *CheckContext, vCenter *VCenter, mockCtrl *gomock.Controller) (AuthManager, error) {
	finder := find.NewFinder(vCenter.VMClient)

	sessionMgr := session.NewManager(vCenter.VMClient)
	userSession, err := sessionMgr.UserSession(ctx.Context)
	if err != nil {
		return nil, err
	}

	validPermissionsAuthManagerClient, err := buildAuthManagerClient(ctx.Context, mockCtrl, finder, userSession.UserName, nil, []string{})
	if err != nil {
		return nil, err
	}
	return validPermissionsAuthManagerClient, nil
}

func buildPermissionGroup(authManagerMock *mock.MockAuthManager,
	managedObjectRef vim25types.ManagedObjectReference,
	username string,
	permissions []string,
	groupName permissionGroup,
	overrideGroup *permissionGroup) {
	permissionToApply := permissions
	if overrideGroup != nil && *overrideGroup == groupName {
		permissionToApply = permissionToApply[:len(permissionToApply)-1]
	}
	authManagerMock.EXPECT().FetchUserPrivilegeOnEntities(gomock.Any(), []vim25types.ManagedObjectReference{
		managedObjectRef,
	}, username).Return([]vim25types.UserPrivilegeResult{
		{
			Privileges: permissionToApply,
		},
	}, nil).AnyTimes()
}

func buildAuthManagerClient(ctx context.Context, mockCtrl *gomock.Controller, finder *find.Finder, username string, overrideGroup *permissionGroup, folders []string) (AuthManager, error) {
	return buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, username, permissions, overrideGroup, folders)
}

// buildAuthManagerClientForMatrix builds a mock AuthManager that grants the
// privileges of matrix to username on every matching vSphere object. When
// overrideGroup is set, the last privilege of that group is omitted, which lets
// tests simulate a missing privilege.
func buildAuthManagerClientForMatrix(ctx context.Context, mockCtrl *gomock.Controller, finder *find.Finder, username string, matrix map[permissionGroup][]string, overrideGroup *permissionGroup, folders []string) (AuthManager, error) {
	authManagerClient := mock.NewMockAuthManager(mockCtrl)
	for groupName, group := range matrix {
		switch groupName {
		case permissionVcenter:
			vcenter, err := finder.Folder(ctx, "/")
			if err != nil {
				return nil, err
			}
			buildPermissionGroup(authManagerClient, vcenter.Reference(), username, group, groupName, overrideGroup)
		case permissionDatacenter:
			datacenters, err := finder.DatacenterList(ctx, "/...")
			if err != nil {
				return nil, err
			}
			for _, datacenter := range datacenters {
				buildPermissionGroup(authManagerClient, datacenter.Reference(), username, group, groupName, overrideGroup)
			}
		case permissionDatastore:
			datastores, err := finder.DatastoreList(ctx, "/...")
			if err != nil {
				return nil, err
			}
			for _, datastore := range datastores {
				buildPermissionGroup(authManagerClient, datastore.Reference(), username, group, groupName, overrideGroup)
			}
		case permissionCluster:
			clusters, err := finder.ClusterComputeResourceList(ctx, "/...")
			if err != nil {
				return nil, err
			}
			for _, cluster := range clusters {
				buildPermissionGroup(authManagerClient, cluster.Reference(), username, group, groupName, overrideGroup)
			}
		case permissionResourcePool:
			resourcePools, err := finder.ResourcePoolList(ctx, "/...")
			if err != nil {
				return nil, err
			}
			for _, resourcePool := range resourcePools {
				buildPermissionGroup(authManagerClient, resourcePool.Reference(), username, group, groupName, overrideGroup)
			}
		case permissionPortgroup:
			networks, err := finder.NetworkList(ctx, "/...")
			if err != nil {
				return nil, err
			}
			for _, network := range networks {
				buildPermissionGroup(authManagerClient, network.Reference(), username, group, groupName, overrideGroup)
			}
		case permissionFolder:
			for _, folder := range folders {
				folder, err := finder.Folder(ctx, folder)
				if err != nil {
					return nil, err
				}
				buildPermissionGroup(authManagerClient, folder.Reference(), username, group, groupName, overrideGroup)
			}
		}
	}

	return authManagerClient, nil
}

// storageMatrixForDatacenterFolders is the storage matrix extended with the
// folder privileges on the datacenter, which is where the role is granted when
// the installer creates the VM folder (no pre-existing folder configured).
func storageMatrixForDatacenterFolders() map[permissionGroup][]string {
	matrix := make(map[permissionGroup][]string, len(componentPermissions[AccountStorage])+1)
	for group, privileges := range componentPermissions[AccountStorage] {
		matrix[group] = append([]string(nil), privileges...)
	}
	matrix[permissionDatacenter] = append([]string(nil), componentPermissions[AccountStorage][permissionFolder]...)
	return matrix
}

func clusterLevelPrivilegeCheck(ctx *CheckContext) error {
	return CheckAccountPermissions(ctx)
}

func vmLevelPrivilegeCheck(ctx *CheckContext) error {
	checks := []NodeCheck{&CheckComputeClusterPermissions{}, &CheckResourcePoolPermissions{}}
	finder := find.NewFinder(ctx.VCenters["dc0"].VMClient)
	virtualMachines, err := finder.VirtualMachineList(ctx.Context, root)
	if err != nil {
		return err
	}
	if len(virtualMachines) == 0 {
		return errors.New("no virtual machines found")
	}
	hosts, err := finder.HostSystemList(ctx.Context, root)
	if len(hosts) == 0 {
		return errors.New("no hosts found")
	}

	var vmToCheck *object.VirtualMachine
	for _, vm := range virtualMachines {
		hs, _ := vm.HostSystem(ctx.Context)
		hostProperties := []string{"summary", "parent"}
		var hostMo mo.HostSystem
		err = vm.Properties(ctx.Context, hs.Reference(), hostProperties, &hostMo)
		if err != nil {
			return errors.New("error getting host mo reference")
		}
		if hostMo.Parent.Type == "ClusterComputeResource" {
			vmToCheck = vm
		}
	}
	if vmToCheck == nil {
		return errors.New("unable to find virtual machine that is a member of a cluster")
	}
	var vmMo mo.VirtualMachine
	err = vmToCheck.Properties(ctx.Context, vmToCheck.Reference(), NodeProperties, &vmMo)
	if err != nil {
		return errors.New("error getting vm mo reference")
	}

	for _, check := range checks {
		err = check.StartCheck()
		if err != nil {
			return err
		}

		err = check.CheckNode(ctx, &v1.Node{}, &vmMo)
		if err != nil {
			return err
		}
	}

	return nil
}

func TestPermissionValidate(t *testing.T) {
	ctx := context.TODO()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	kubeClient := &testlib.FakeKubeClient{
		Infrastructure: testlib.Infrastructure(),
		Nodes:          testlib.DefaultNodes(),
	}

	simctx, cleanup, err := SetupSimulator(kubeClient, testlib.DefaultModel)
	if err != nil {
		t.Fatalf("setupSimulator failed: %s", err)
	}
	defer cleanup()

	// All tests here assume 1 vcenter.
	finder := find.NewFinder(simctx.VCenters["dc0"].VMClient)

	if err != nil {
		t.Error(err)
		return
	}

	sessionMgr := session.NewManager(simctx.VCenters["dc0"].VMClient)
	userSession, err := sessionMgr.UserSession(simctx.Context)
	if err != nil {
		t.Error(err)
		return
	}

	var folders = []string{"/DC0/vm"}
	validPermissionsAuthManagerClient, err := buildAuthManagerClient(ctx, mockCtrl, finder, userSession.UserName, nil, folders)
	if err != nil {
		t.Error(err)
		return
	}

	missingVCenterPermissionsClient, err := buildAuthManagerClient(ctx, mockCtrl, finder, userSession.UserName, &permissionVcenter, folders)
	if err != nil {
		t.Error(err)
		return
	}

	missingClusterPermissionsClient, err := buildAuthManagerClient(ctx, mockCtrl, finder, userSession.UserName, &permissionCluster, folders)
	if err != nil {
		t.Error(err)
		return
	}

	missingResourcePoolPermissionClient, err := buildAuthManagerClient(ctx, mockCtrl, finder, userSession.UserName, &permissionResourcePool, folders)
	if err != nil {
		t.Error(err)
		return
	}

	missingDatastorePermissionsClient, err := buildAuthManagerClient(ctx, mockCtrl, finder, userSession.UserName, &permissionDatastore, folders)
	if err != nil {
		t.Error(err)
		return
	}

	missingDatacenterPermissionsClient, err := buildAuthManagerClient(ctx, mockCtrl, finder, userSession.UserName, &permissionDatacenter, folders)
	if err != nil {
		t.Error(err)
		return
	}

	missingFolderPermissionsClient, err := buildAuthManagerClient(ctx, mockCtrl, finder, userSession.UserName, &permissionFolder, folders)
	if err != nil {
		t.Error(err)
		return
	}

	tests := []struct {
		name                 string
		expectErr            string
		validationMethod     func(*CheckContext) error
		authManager          AuthManager
		existingResourcePool bool // Simulates a cluster installed with pre-existing resource pool
	}{
		{
			name:             "valid Permissions",
			authManager:      validPermissionsAuthManagerClient,
			validationMethod: clusterLevelPrivilegeCheck,
		},
		{
			name:             "missing vCenter Permissions",
			authManager:      missingVCenterPermissionsClient,
			expectErr:        "missing privileges for vcenter: StorageProfile.View",
			validationMethod: clusterLevelPrivilegeCheck,
		},
		{
			name:                 "missing cluster Permissions",
			authManager:          missingClusterPermissionsClient,
			expectErr:            "missing privileges for compute cluster DC1_C0: VirtualMachine.Config.AddNewDisk",
			validationMethod:     vmLevelPrivilegeCheck,
			existingResourcePool: false,
		},
		{
			name:                 "missing cluster read Permissions",
			authManager:          missingClusterPermissionsClient,
			expectErr:            "",
			validationMethod:     vmLevelPrivilegeCheck,
			existingResourcePool: true,
		},
		{
			name:                 "missing resource pool Permissions",
			authManager:          missingResourcePoolPermissionClient,
			expectErr:            "missing privileges for resource pool /F0/DC1/host/F0/DC1_C0/Resources: VirtualMachine.Config.AddNewDisk",
			validationMethod:     vmLevelPrivilegeCheck,
			existingResourcePool: true,
		},
		{
			name:             "missing datacenter Permissions",
			authManager:      missingDatacenterPermissionsClient,
			expectErr:        "missing privileges for datacenter DC0: System.Read",
			validationMethod: clusterLevelPrivilegeCheck,
		},
		{
			name:             "missing datastore Permissions",
			authManager:      missingDatastorePermissionsClient,
			expectErr:        "missing privileges for datastore LocalDS_0: InventoryService.Tagging.ObjectAttachable",
			validationMethod: clusterLevelPrivilegeCheck,
		},
		{
			name:             "missing user-defined folder Permissions",
			authManager:      missingFolderPermissionsClient,
			expectErr:        "missing privileges for folder: VirtualMachine.Provisioning.DeployTemplate",
			validationMethod: clusterLevelPrivilegeCheck,
		},
	}

	// Assume using legacy config.
	if simctx.VMConfig.LegacyConfig == nil {
		t.Errorf("StartCheck failed: %s", err)
		return
	}
	resourcePoolPath := simctx.VMConfig.LegacyConfig.Workspace.ResourcePoolPath
	for _, test := range tests {
		simctx.VCenters["dc0"].AuthManager = test.authManager
		t.Run(test.name, func(t *testing.T) {
			// Set and unset the resource pool depending on the test
			if !test.existingResourcePool {
				simctx.VMConfig.LegacyConfig.Workspace.ResourcePoolPath = ""
			} else {
				simctx.VMConfig.LegacyConfig.Workspace.ResourcePoolPath = resourcePoolPath
			}

			err := test.validationMethod(simctx)
			if test.expectErr == "" {
				assert.NoError(t, err)
			} else {
				assert.Regexp(t, test.expectErr, err)
			}
		})
	}
}

// TestComponentScopedPermissionValidate validates that each check uses the
// account that owns the operation: the detector's own account for its
// read-only diagnostics, the machine management account for VM placement and
// the storage account for datastore operations.
func TestComponentScopedPermissionValidate(t *testing.T) {
	ctx := context.TODO()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	kubeClient := &testlib.FakeKubeClient{
		Infrastructure: testlib.InfrastructureWithFailureDomain(),
	}

	simctx, cleanup, err := SetupSimulator(kubeClient, testlib.DefaultModel)
	if err != nil {
		t.Fatalf("setupSimulator failed: %s", err)
	}
	defer cleanup()

	vCenter := simctx.VCenters["dc0"]
	finder := find.NewFinder(vCenter.VMClient)

	// Derive the component usernames from the simulator's account so that no
	// credential-like literal appears in the test source.
	machineManagementUser := vCenter.Username + "-machine"
	storageUser := vCenter.Username + "-storage"

	type accountMocks struct {
		detector AuthManager
		machine  AuthManager
		storage  AuthManager
	}

	buildMocks := func(detectorOverride, machineOverride, storageOverride *permissionGroup) (accountMocks, error) {
		detector, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, vCenter.Username, componentPermissions[AccountVSphereProblemDetector], detectorOverride, nil)
		if err != nil {
			return accountMocks{}, err
		}
		machine, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, machineManagementUser, componentPermissions[AccountMachineManagement], machineOverride, nil)
		if err != nil {
			return accountMocks{}, err
		}
		storage, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, storageUser, storageMatrixForDatacenterFolders(), storageOverride, nil)
		if err != nil {
			return accountMocks{}, err
		}
		return accountMocks{detector: detector, machine: machine, storage: storage}, nil
	}

	setAccounts := func(mocks accountMocks) {
		vCenter.AuthManager = mocks.detector
		vCenter.ComponentCredentials = map[ComponentAccount]*ComponentAccountCredentials{
			AccountMachineManagement: {Username: machineManagementUser, AuthManager: mocks.machine},
			AccountStorage:           {Username: storageUser, AuthManager: mocks.storage},
		}
		vCenter.CredentialMode = CredentialModeComponentScoped
	}

	tests := []struct {
		name            string
		expectErr       string
		detectorMissing *permissionGroup
		machineMissing  *permissionGroup
		storageMissing  *permissionGroup
	}{
		{
			name: "correctly scoped accounts pass",
		},
		{
			name:            "detector account missing datastore browse",
			detectorMissing: &permissionDatastore,
			expectErr:       "vsphereProblemDetector account .* on vCenter dc0: missing privileges for datastore LocalDS_0: Datastore.Browse",
		},
		{
			name:           "machine management account missing VM placement",
			machineMissing: &permissionCluster,
			expectErr:      "machineManagement account .* on vCenter dc0: missing privileges for compute cluster /DC0/host/DC0_C0: VirtualMachine.Config.AddNewDisk",
		},
		{
			name:           "storage account missing datastore privileges",
			storageMissing: &permissionDatastore,
			expectErr:      "storage account .* on vCenter dc0: missing privileges for datastore LocalDS_0: System.Read",
		},
		{
			name: "storage account missing VM disk privileges on the datacenter",
			// With no pre-existing folder the storage role is granted on the
			// datacenter, so the folder privileges are validated there.
			storageMissing: &permissionDatacenter,
			expectErr:      "storage account .* on vCenter dc0: missing privileges for datacenter DC0: VirtualMachine.Config.AddRemoveDevice",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mocks, err := buildMocks(test.detectorMissing, test.machineMissing, test.storageMissing)
			if err != nil {
				t.Fatalf("failed to build auth managers: %v", err)
			}
			setAccounts(mocks)

			err = CheckAccountPermissions(simctx)
			if test.expectErr == "" {
				assert.NoError(t, err)
			} else {
				assert.Regexp(t, test.expectErr, err)
			}
		})
	}
}

// TestComponentScopedNodePermissions validates that the node-level placement
// checks use the machine management account, including when a privilege is
// missing, for both the compute-cluster and custom-resource-pool paths.
func TestComponentScopedNodePermissions(t *testing.T) {
	ctx := context.TODO()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	kubeClient := &testlib.FakeKubeClient{
		Infrastructure: testlib.InfrastructureWithFailureDomain(),
	}

	simctx, cleanup, err := SetupSimulator(kubeClient, testlib.DefaultModel)
	if err != nil {
		t.Fatalf("setupSimulator failed: %s", err)
	}
	defer cleanup()

	vCenter := simctx.VCenters["dc0"]
	finder := find.NewFinder(vCenter.VMClient)
	machineManagementUser := vCenter.Username + "-machine"
	vCenter.CredentialMode = CredentialModeComponentScoped

	resourcePoolPath := simctx.VMConfig.LegacyConfig.Workspace.ResourcePoolPath

	tests := []struct {
		name               string
		customResourcePool bool
		override           *permissionGroup
		expectErr          string
	}{
		{
			name: "default resource pool, valid",
		},
		{
			name:     "default resource pool, missing compute cluster privilege",
			override: &permissionCluster,
			// The cluster group ends with VirtualMachine.Config.AddNewDisk.
			expectErr: "machineManagement account .* on vCenter dc0: missing privileges for compute cluster .*: VirtualMachine.Config.AddNewDisk",
		},
		{
			name:               "custom resource pool, valid",
			customResourcePool: true,
		},
		{
			name:               "custom resource pool, missing resource pool privilege",
			customResourcePool: true,
			override:           &permissionResourcePool,
			// The resource pool group ends with VirtualMachine.Config.AddNewDisk.
			expectErr: "machineManagement account .* on vCenter dc0: missing privileges for resource pool .*: VirtualMachine.Config.AddNewDisk",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			machineAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, machineManagementUser, componentPermissions[AccountMachineManagement], test.override, nil)
			if err != nil {
				t.Fatalf("failed to build auth manager: %v", err)
			}
			vCenter.ComponentCredentials = map[ComponentAccount]*ComponentAccountCredentials{
				AccountMachineManagement: {Username: machineManagementUser, AuthManager: machineAuth},
			}

			if test.customResourcePool {
				simctx.VMConfig.LegacyConfig.Workspace.ResourcePoolPath = resourcePoolPath
			} else {
				simctx.VMConfig.LegacyConfig.Workspace.ResourcePoolPath = ""
			}

			err = vmLevelPrivilegeCheck(simctx)
			if test.expectErr == "" {
				assert.NoError(t, err)
			} else {
				assert.Regexp(t, test.expectErr, err)
			}
		})
	}
}

// TestComponentScopedDatastorePermissions validates that the datastore checks
// use the storage account in component-scoped mode.
func TestComponentScopedDatastorePermissions(t *testing.T) {
	ctx := context.TODO()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	kubeClient := &testlib.FakeKubeClient{
		Infrastructure: testlib.InfrastructureWithFailureDomain(),
	}

	simctx, cleanup, err := SetupSimulator(kubeClient, testlib.DefaultModel)
	if err != nil {
		t.Fatalf("setupSimulator failed: %s", err)
	}
	defer cleanup()

	vCenter := simctx.VCenters["dc0"]
	finder := find.NewFinder(vCenter.VMClient)
	storageUser := vCenter.Username + "-storage"

	vCenter.CredentialMode = CredentialModeComponentScoped
	for _, missing := range []*permissionGroup{nil, &permissionDatastore} {
		storageAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, storageUser, componentPermissions[AccountStorage], missing, nil)
		if err != nil {
			t.Fatalf("failed to build auth manager: %v", err)
		}
		vCenter.ComponentCredentials = map[ComponentAccount]*ComponentAccountCredentials{
			AccountStorage: {Username: storageUser, AuthManager: storageAuth},
		}

		err = CheckDefaultDatastore(simctx)
		if missing == nil {
			assert.NoError(t, err)
		} else {
			assert.Regexp(t, "storage account .* on vCenter dc0: missing privileges for datastore LocalDS_0: System.Read", err)
		}
	}
}

// TestComponentScopedHostGroupPermissions validates that a HostGroup failure
// domain requires the machine management account to reconfigure the compute
// cluster, whether or not a custom resource pool is used.
func TestComponentScopedHostGroupPermissions(t *testing.T) {
	ctx := context.TODO()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	kubeClient := &testlib.FakeKubeClient{
		Infrastructure: testlib.InfrastructureWithFailureDomain(func(infra *ocpv1.Infrastructure) {
			infra.Spec.PlatformSpec.VSphere.FailureDomains[0].ZoneAffinity = &ocpv1.VSphereFailureDomainZoneAffinity{
				Type: ocpv1.HostGroupFailureDomainZone,
			}
		}),
	}

	simctx, cleanup, err := SetupSimulator(kubeClient, testlib.DefaultModel)
	if err != nil {
		t.Fatalf("setupSimulator failed: %s", err)
	}
	defer cleanup()

	vCenter := simctx.VCenters["dc0"]
	finder := find.NewFinder(vCenter.VMClient)
	machineManagementUser := vCenter.Username + "-machine"
	storageUser := vCenter.Username + "-storage"

	// Mirror what the installer does for HostGroup failure domains: the machine
	// management cluster matrix gains Host.Inventory.EditCluster.
	machineMatrix := make(map[permissionGroup][]string, len(componentPermissions[AccountMachineManagement]))
	for group, privileges := range componentPermissions[AccountMachineManagement] {
		machineMatrix[group] = append([]string(nil), privileges...)
	}
	machineMatrix[permissionCluster] = append(machineMatrix[permissionCluster], vmGroupReconfigurationPrivilege)

	detectorAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, vCenter.Username, componentPermissions[AccountVSphereProblemDetector], nil, nil)
	if err != nil {
		t.Fatalf("failed to build detector auth manager: %v", err)
	}
	storageAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, storageUser, storageMatrixForDatacenterFolders(), nil, nil)
	if err != nil {
		t.Fatalf("failed to build storage auth manager: %v", err)
	}
	vCenter.AuthManager = detectorAuth
	vCenter.CredentialMode = CredentialModeComponentScoped
	simctx.VCenters["dc0"].ComponentCredentials = map[ComponentAccount]*ComponentAccountCredentials{
		AccountStorage: {Username: storageUser, AuthManager: storageAuth},
	}

	t.Run("EditCluster present", func(t *testing.T) {
		machineAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, machineManagementUser, machineMatrix, nil, nil)
		if err != nil {
			t.Fatalf("failed to build machine auth manager: %v", err)
		}
		vCenter.ComponentCredentials[AccountMachineManagement] = &ComponentAccountCredentials{
			Username:    machineManagementUser,
			AuthManager: machineAuth,
		}
		assert.NoError(t, CheckAccountPermissions(simctx))
	})

	t.Run("EditCluster missing", func(t *testing.T) {
		override := permissionCluster
		machineAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, machineManagementUser, machineMatrix, &override, nil)
		if err != nil {
			t.Fatalf("failed to build machine auth manager: %v", err)
		}
		vCenter.ComponentCredentials[AccountMachineManagement] = &ComponentAccountCredentials{
			Username:    machineManagementUser,
			AuthManager: machineAuth,
		}
		err = CheckAccountPermissions(simctx)
		assert.Regexp(t, "machineManagement account .* on vCenter dc0: missing privileges for compute cluster /DC0/host/DC0_C0: Host.Inventory.EditCluster", err)
	})

	// A custom resource pool moves the placement privileges to the pool, but a
	// HostGroup failure domain still requires the cluster reconfiguration.
	t.Run("custom resource pool still requires EditCluster", func(t *testing.T) {
		simctx.PlatformSpec.FailureDomains[0].Topology.ResourcePool = "/DC0/host/DC0_C0/Resources"
		defer func() {
			simctx.PlatformSpec.FailureDomains[0].Topology.ResourcePool = ""
		}()

		for _, test := range []struct {
			name      string
			override  *permissionGroup
			expectErr bool
		}{
			{name: "EditCluster present"},
			{name: "EditCluster missing", override: &permissionCluster, expectErr: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				machineAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, machineManagementUser, machineMatrix, test.override, nil)
				if err != nil {
					t.Fatalf("failed to build machine auth manager: %v", err)
				}
				vCenter.ComponentCredentials[AccountMachineManagement] = &ComponentAccountCredentials{
					Username:    machineManagementUser,
					AuthManager: machineAuth,
				}
				err = CheckAccountPermissions(simctx)
				if test.expectErr {
					assert.Regexp(t, "machineManagement account .* on vCenter dc0: missing privileges for compute cluster /DC0/host/DC0_C0 VM group reconfiguration: Host.Inventory.EditCluster", err)
				} else {
					assert.NoError(t, err)
				}
			})
		}
	})
}

// TestMixedCredentialModePerVCenter verifies that the credential mode is
// evaluated per vCenter. A multi-vCenter cluster with one component-scoped
// vCenter must not force the other vCenter onto the component-scoped path,
// which would report missing component credentials that are not needed there.
func TestMixedCredentialModePerVCenter(t *testing.T) {
	ctx := context.TODO()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	kubeClient := &testlib.FakeKubeClient{
		Infrastructure: testlib.InfrastructureWithMultiVCenters(),
	}
	simctx, cleanup, err := SetupSimulatorWithConfig(kubeClient, testlib.DefaultModel, "config_multi-vcenter.ini")
	if err != nil {
		t.Fatalf("setupSimulator failed: %s", err)
	}
	defer cleanup()

	scopedVCenter := simctx.VCenters["vcenter.test.openshift.com"]
	globalVCenter := simctx.VCenters["vcenter2.test.openshift.com"]
	if scopedVCenter == nil || globalVCenter == nil {
		t.Fatalf("expected both simulators, got %v", simctx.VCenters)
	}

	// Derive the component usernames from the simulator's account so that no
	// credential-like literal appears in the test source.
	machineManagementUser := scopedVCenter.Username + "-machine"
	storageUser := scopedVCenter.Username + "-storage"

	scopedFinder := find.NewFinder(scopedVCenter.VMClient)
	detectorAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, scopedFinder, scopedVCenter.Username, componentPermissions[AccountVSphereProblemDetector], nil, nil)
	if err != nil {
		t.Fatalf("failed to build detector auth manager: %v", err)
	}
	machineAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, scopedFinder, machineManagementUser, componentPermissions[AccountMachineManagement], nil, nil)
	if err != nil {
		t.Fatalf("failed to build machine auth manager: %v", err)
	}
	storageAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, scopedFinder, storageUser, storageMatrixForDatacenterFolders(), nil, nil)
	if err != nil {
		t.Fatalf("failed to build storage auth manager: %v", err)
	}

	scopedVCenter.CredentialMode = CredentialModeComponentScoped
	scopedVCenter.AuthManager = detectorAuth
	scopedVCenter.ComponentCredentials = map[ComponentAccount]*ComponentAccountCredentials{
		AccountMachineManagement: {Username: machineManagementUser, AuthManager: machineAuth},
		AccountStorage:           {Username: storageUser, AuthManager: storageAuth},
	}

	// The other vCenter keeps global credentials and must only need its own
	// account.
	globalFinder := find.NewFinder(globalVCenter.VMClient)
	globalAuth, err := buildAuthManagerClient(ctx, mockCtrl, globalFinder, globalVCenter.Username, nil, nil)
	if err != nil {
		t.Fatalf("failed to build global auth manager: %v", err)
	}
	globalVCenter.AuthManager = globalAuth
	globalVCenter.CredentialMode = CredentialModeGlobal

	assert.NoError(t, CheckAccountPermissions(simctx))
}

// TestComponentScopedMachineConfigOperatorPermissions validates that the
// Machine Config Operator account is checked when it is delivered, and that a
// cluster without it is not reported.
func TestComponentScopedMachineConfigOperatorPermissions(t *testing.T) {
	ctx := context.TODO()
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	kubeClient := &testlib.FakeKubeClient{
		Infrastructure: testlib.InfrastructureWithFailureDomain(),
	}
	simctx, cleanup, err := SetupSimulator(kubeClient, testlib.DefaultModel)
	if err != nil {
		t.Fatalf("setupSimulator failed: %s", err)
	}
	defer cleanup()

	vCenter := simctx.VCenters["dc0"]
	finder := find.NewFinder(vCenter.VMClient)

	machineManagementUser := vCenter.Username + "-machine"
	mcoUser := vCenter.Username + "-mco"
	storageUser := vCenter.Username + "-storage"

	detectorAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, vCenter.Username, componentPermissions[AccountVSphereProblemDetector], nil, nil)
	if err != nil {
		t.Fatalf("failed to build detector auth manager: %v", err)
	}
	machineAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, machineManagementUser, componentPermissions[AccountMachineManagement], nil, nil)
	if err != nil {
		t.Fatalf("failed to build machine auth manager: %v", err)
	}
	storageAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, storageUser, storageMatrixForDatacenterFolders(), nil, nil)
	if err != nil {
		t.Fatalf("failed to build storage auth manager: %v", err)
	}

	vCenter.AuthManager = detectorAuth
	vCenter.CredentialMode = CredentialModeComponentScoped
	vCenter.ComponentCredentials = map[ComponentAccount]*ComponentAccountCredentials{
		AccountMachineManagement: {Username: machineManagementUser, AuthManager: machineAuth},
		AccountStorage:           {Username: storageUser, AuthManager: storageAuth},
	}

	t.Run("account not delivered is not reported", func(t *testing.T) {
		delete(vCenter.ComponentCredentials, AccountMachineConfigOperator)
		assert.NoError(t, CheckAccountPermissions(simctx))
	})

	tests := []struct {
		name      string
		override  *permissionGroup
		expectErr string
	}{
		{
			name: "account delivered and correctly scoped",
		},
		{
			name:      "missing datastore privileges",
			override:  &permissionDatastore,
			expectErr: "machineConfigOperator account .* on vCenter dc0: missing privileges for datastore LocalDS_0: Datastore.FileManagement",
		},
		{
			name:      "missing datacenter privileges",
			override:  &permissionDatacenter,
			expectErr: "machineConfigOperator account .* on vCenter dc0: missing privileges for datacenter DC0: VirtualMachine.Provisioning.MarkAsTemplate",
		},
		{
			name:      "missing default resource pool privileges",
			override:  &permissionResourcePool,
			expectErr: "machineConfigOperator account .* on vCenter dc0: missing privileges for default resource pool of compute cluster /DC0/host/DC0_C0: VirtualMachine.Config.AddNewDisk",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mcoAuth, err := buildAuthManagerClientForMatrix(ctx, mockCtrl, finder, mcoUser, componentPermissions[AccountMachineConfigOperator], test.override, nil)
			if err != nil {
				t.Fatalf("failed to build MCO auth manager: %v", err)
			}
			vCenter.ComponentCredentials[AccountMachineConfigOperator] = &ComponentAccountCredentials{
				Username:    mcoUser,
				AuthManager: mcoAuth,
			}

			err = CheckAccountPermissions(simctx)
			if test.expectErr == "" {
				assert.NoError(t, err)
			} else {
				assert.Regexp(t, test.expectErr, err)
			}
		})
	}
}
