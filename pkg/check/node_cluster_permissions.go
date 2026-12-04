package check

import (
	"fmt"
	"strings"

	"github.com/vmware/govmomi/vim25/mo"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// CheckComputeClusterPermissions confirms that resources associated with the node maintain required privileges.
type CheckComputeClusterPermissions struct {
	computeClusters map[string]*mo.ClusterComputeResource
}

var _ NodeCheck = &CheckComputeClusterPermissions{}

func (c *CheckComputeClusterPermissions) Name() string {
	return "CheckComputeClusterPermissions"
}

func (c *CheckComputeClusterPermissions) StartCheck() error {
	c.computeClusters = make(map[string]*mo.ClusterComputeResource)
	return nil
}

func (c *CheckComputeClusterPermissions) checkComputeClusterPrivileges(ctx *CheckContext, vCenter *VCenter, vm *mo.VirtualMachine, readOnly bool) error {
	cluster, err := getComputeCluster(ctx, vCenter, vm.Runtime.Host.Reference())
	if err != nil {
		klog.Infof("compute cluster resource could not be obtained for %v", vm.Reference())
		return nil
	}

	if readOnly {
		// Having read only privilege is implied if we don't trigger the error above.
		klog.Infof("confirmed read-only permissions for %v", vm.Reference())
		return nil
	}

	if _, ok := c.computeClusters[cluster.Name]; ok {
		klog.Infof("privileges for compute cluster %v have already been checked", cluster.Name)
		return nil
	}
	c.computeClusters[cluster.Name] = cluster

	if vCenter.componentScoped() {
		// VM placement is owned by the machine management account.
		if err := checkComponentPrivileges(ctx, vCenter, AccountMachineManagement, cluster.Reference(), permissionCluster, fmt.Sprintf("compute cluster %s", cluster.Name)); err != nil {
			return err
		}
		return nil
	}

	if err := comparePrivileges(ctx.Context, vCenter.Username, cluster.Reference(), vCenter.AuthManager, permissions[permissionCluster]); err != nil {
		return fmt.Errorf("missing privileges for compute cluster %s: %s", cluster.Name, err.Error())
	}
	return nil
}

func (c *CheckComputeClusterPermissions) CheckNode(ctx *CheckContext, node *v1.Node, vm *mo.VirtualMachine) error {
	var errs []error
	readOnly := false

	vCenterInfo, err := GetVCenter(ctx, node)
	if err != nil {
		return fmt.Errorf("unable to check node %s: %s", node.Name, err)
	}

	// If pre-existing resource pool was defined, only check cluster for read privilege
	// Note: Older installs use legacy config.  Newer installs are using the yaml and this field is not in there, so we'll
	// fall back to using infrastructure.
	if ctx.VMConfig.LegacyConfig != nil && ctx.VMConfig.LegacyConfig.Workspace.ResourcePoolPath != "" {
		klog.Info("Detected legacy config with custom ResourcePool")
		readOnly = true
	} else if ctx.PlatformSpec != nil {
		// Read region/zone labels, falling back to beta labels for older clusters
		region := node.Labels[v1.LabelTopologyRegion]
		if len(region) == 0 {
			region = node.Labels[v1.LabelFailureDomainBetaRegion]
		}
		zone := node.Labels[v1.LabelTopologyZone]
		if len(zone) == 0 {
			zone = node.Labels[v1.LabelFailureDomainBetaZone]
		}

		// Special case: if there's only one failure domain with a custom ResourcePool,
		// assume it applies to all nodes (common in single-zone installs where region/zone labels may be fake)
		if len(ctx.PlatformSpec.FailureDomains) == 1 {
			fd := ctx.PlatformSpec.FailureDomains[0]
			rp := fd.Topology.ResourcePool
			if rp != "" && !strings.HasSuffix(rp, "/Resources") {
				klog.Info("Detected single failure domain with custom ResourcePool")
				readOnly = true
			}
		} else {
			// Multiple failure domains: match by region/zone labels
			for _, fd := range ctx.PlatformSpec.FailureDomains {
				rp := fd.Topology.ResourcePool
				if fd.Region == region && fd.Zone == zone && rp != "" && !strings.HasSuffix(rp, "/Resources") {
					klog.Info("Detected failure domain with custom ResourcePool")
					readOnly = true
					break
				}
			}
		}
	}
	klog.V(4).Infof("Is compute cluster read only? %v", readOnly)

	err = c.checkComputeClusterPrivileges(ctx, vCenterInfo, vm, readOnly)
	if err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return join(errs)
	}
	return nil
}

func (c *CheckComputeClusterPermissions) FinishCheck(ctx *CheckContext) {}
