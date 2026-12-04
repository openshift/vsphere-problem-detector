package operator

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	ocpv1 "github.com/openshift/api/config/v1"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vapi/rest"
	vapitags "github.com/vmware/govmomi/vapi/tags"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	corelister "k8s.io/client-go/listers/core/v1"
	vspherecfg "k8s.io/cloud-provider-vsphere/pkg/common/config"
	"k8s.io/klog/v2"

	"github.com/openshift/vsphere-problem-detector/pkg/cache"
	"github.com/openshift/vsphere-problem-detector/pkg/check"
	"github.com/openshift/vsphere-problem-detector/pkg/log"
	"github.com/openshift/vsphere-problem-detector/pkg/util"
	"github.com/openshift/vsphere-problem-detector/pkg/version"
)

type vSphereCheckerInterface interface {
	runChecks(context.Context, *util.ClusterInfo) (*ResultCollector, error)
}

type vSphereChecker struct {
	controller *vSphereProblemDetectorController
}

// componentCredentialRef identifies the Secret that holds a component's
// vCenter account when the cluster uses component-scoped credentials.
type componentCredentialRef struct {
	account    check.ComponentAccount
	namespace  string
	secretName string
}

// componentCredentialRefs lists the in-cluster components whose privileges the
// detector validates with their own account. The detector's own account is
// always read from its own Secret.
var componentCredentialRefs = []componentCredentialRef{
	{check.AccountMachineManagement, machineAPINamespace, machineAPICredentialsSecretName},
	{check.AccountMachineConfigOperator, machineConfigOperatorNamespace, machineConfigOperatorSecretName},
	{check.AccountStorage, csiNamespace, csiCredentialsSecretName},
}

var _ vSphereCheckerInterface = &vSphereChecker{}

func newVSphereChecker(c *vSphereProblemDetectorController) vSphereCheckerInterface {
	return &vSphereChecker{controller: c}
}

func (v *vSphereChecker) runChecks(ctx context.Context, clusterInfo *util.ClusterInfo) (*ResultCollector, error) {

	v.controller.metricsCollector.StartMetricCollection()

	resultCollector := NewResultsCollector()

	checkContext, err := v.connect(ctx)
	if err != nil {
		return resultCollector, err
	}

	defer func() {
		for _, vCenter := range checkContext.VCenters {
			for account, credentials := range vCenter.ComponentCredentials {
				if credentials.GovmomiClient == nil {
					continue
				}
				if err := credentials.GovmomiClient.Logout(ctx); err != nil {
					log.Logf("Failed to logout %s account: %v", account, err)
				}
			}
			if err := vCenter.GovmomiClient.Logout(ctx); err != nil {
				log.Logf("Failed to logout: %v", err)
			}
		}
	}()

	// Get the fully-qualified vsphere username
	authMgrs := make(map[string]check.AuthManager)
	userNames := make(map[string]string)
	for index := range checkContext.VCenters {
		vc := checkContext.VCenters[index]
		sessionMgr := session.NewManager(vc.VMClient)
		user, err := sessionMgr.UserSession(ctx)
		if err != nil {
			return resultCollector, fmt.Errorf("unable to run checks: %v", err)
		}
		if user == nil {
			return resultCollector, fmt.Errorf("unable to run checks: empty user session for vCenter %s", vc.VCenterName)
		}

		authMgrs[vc.VCenterName] = object.NewAuthorizationManager(vc.VMClient)
		userNames[vc.VCenterName] = user.UserName
	}

	infra, err := v.controller.GetInfrastructure(ctx)
	if err != nil {
		return nil, err
	}

	checkContext.Context = ctx
	for index := range checkContext.VCenters {
		vc := checkContext.VCenters[index]
		vc.AuthManager = authMgrs[vc.VCenterName]
		vc.Username = userNames[vc.VCenterName]
	}
	checkContext.KubeClient = v.controller
	checkContext.ClusterInfo = clusterInfo
	checkContext.MetricsCollector = v.controller.metricsCollector

	check.ConvertToPlatformSpec(infra, checkContext)

	checkRunner := NewCheckThreadPool(parallelVSPhereCalls, channelBufferSize)

	v.enqueueClusterChecks(checkContext, checkRunner, resultCollector)
	if err := v.enqueueNodeChecks(checkContext, checkRunner, resultCollector); err != nil {
		v.controller.metricsCollector.FinishedAllChecks()
		return resultCollector, err
	}

	klog.V(4).Infof("Waiting for all checks")
	if err := checkRunner.Wait(ctx); err != nil {
		log.Logf("error waiting for metrics checks to finish: %v", err)
		v.controller.metricsCollector.FinishedAllChecks()
		return resultCollector, err
	}
	v.finishNodeChecks(checkContext)
	klog.Infof("Finished running all vSphere specific checks in the cluster")
	v.controller.metricsCollector.FinishedAllChecks()
	return resultCollector, nil
}

func (c *vSphereChecker) connect(ctx context.Context) (checkContext *check.CheckContext, retErr error) {
	cfgString, err := c.getVSphereConfig(ctx)
	if err != nil {
		return nil, err
	}

	// intree configuration
	cfg, err := parseConfig(cfgString)
	if err != nil {
		return nil, fmt.Errorf("failed to parse config: %s", err)
	}

	// Clean up every session opened so far if connect fails part-way. On
	// success the caller (runChecks) owns the logout.
	componentCredentialErrorMetric.Reset()
	// Initialize the series once per sync so a successful login on one vCenter
	// cannot clear another vCenter's failure (the metric has no vCenter label).
	for _, ref := range componentCredentialRefs {
		for _, reason := range []string{"InvalidSecret", "InvalidCredentials", "InvalidSession"} {
			componentCredentialErrorMetric.WithLabelValues(string(ref.account), reason).Set(0)
		}
	}
	var openedClients []*govmomi.Client
	defer func() {
		if retErr == nil {
			return
		}
		for _, client := range openedClients {
			// Use a fresh, bounded context: ctx may be the reason connect()
			// failed (cancelled/timed out), and an unbounded context could
			// block setup failure on a stalled vCenter.
			logoutCtx, cancel := context.WithTimeout(context.Background(), *util.Timeout)
			err := client.Logout(logoutCtx)
			cancel()
			if err != nil {
				log.Logf("Failed to logout session during failed connect: %v", err)
			}
		}
	}()

	// Gather the detector's credentials and the component credentials before
	// connecting. The credential mode is determined per vCenter by whether the
	// component Secrets hold an account different from the detector's own: with
	// global credentials the Cloud Credential Operator copies the same account
	// into every component Secret.
	credentialsByServer := make(map[string]*vcenterCredentials)
	for _, vCenter := range cfg.Config.VirtualCenter {
		ownUsername, ownPassword, err := c.getCredentials(vCenter.VCenterIP)
		if err != nil {
			return nil, fmt.Errorf("failed to get credentials to %s: %v", vCenter.VCenterIP, err)
		}

		vcCredentials := &vcenterCredentials{
			username:        ownUsername,
			password:        ownPassword,
			components:      make(map[check.ComponentAccount]componentCredential),
			componentErrors: make(map[check.ComponentAccount]error),
		}
		for _, ref := range componentCredentialRefs {
			username, password, found, err := c.getComponentCredentials(ref, vCenter.VCenterIP)
			if err != nil {
				// The Secret exists but is malformed. Record the error so the
				// owning account's check reports it instead of silently
				// falling back to global validation.
				vcCredentials.componentErrors[ref.account] = err
				continue
			}
			if !found {
				continue
			}
			vcCredentials.components[ref.account] = componentCredential{
				username:   username,
				password:   password,
				namespace:  ref.namespace,
				secretName: ref.secretName,
			}
		}
		vcCredentials.componentScoped = isComponentScoped(ownUsername, vcCredentials.components) || len(vcCredentials.componentErrors) > 0
		credentialsByServer[vCenter.VCenterIP] = vcCredentials
	}

	vCenters := make(map[string]*check.VCenter)
	for _, vCenter := range cfg.Config.VirtualCenter {
		vcCredentials := credentialsByServer[vCenter.VCenterIP]
		username := vcCredentials.username
		password := vcCredentials.password

		vmClient, restClient, err := newClient(ctx, vCenter, username, password)
		if err != nil {
			if strings.Index(username, "\n") != -1 {
				syncErrrorMetric.WithLabelValues("UsernameWithNewLine").Set(1)
				return nil, fmt.Errorf("failed to connect to %s: username in credentials contains new line", vCenter.VCenterIP)
			} else {
				syncErrrorMetric.WithLabelValues("UsernameWithNewLine").Set(0)
			}

			if strings.Index(password, "\n") != -1 {
				syncErrrorMetric.WithLabelValues("PasswordWithNewLine").Set(1)
				return nil, fmt.Errorf("failed to connect to %s: password in credentials contains new line", vCenter.VCenterIP)
			} else {
				syncErrrorMetric.WithLabelValues("PasswordWithNewLine").Set(0)
			}
			syncErrrorMetric.WithLabelValues("InvalidCredentials").Set(1)
			return nil, fmt.Errorf("failed to connect to %s: %s", vCenter.VCenterIP, err)
		} else {
			syncErrrorMetric.WithLabelValues("InvalidCredentials").Set(0)
		}
		openedClients = append(openedClients, vmClient)
		if _, ok := cfg.Config.VirtualCenter[vCenter.VCenterIP]; ok {
			cfg.Config.VirtualCenter[vCenter.VCenterIP].User = username
		}

		if !isValidvCenterUsernameWithDomain(username) {
			klog.Warningf("vCenter username for %s is without domain, please consider using username with full domain name", vCenter.VCenterIP)
			syncErrrorMetric.WithLabelValues("UsernameWithoutDomain").Set(1)
		} else {
			syncErrrorMetric.WithLabelValues("UsernameWithoutDomain").Set(0)
		}

		klog.V(2).Infof("Connected to %s as %s", vCenter.VCenterIP, username)

		vCenterInfo := check.VCenter{
			VCenterName:    vCenter.VCenterIP,
			TagManager:     vapitags.NewManager(restClient),
			GovmomiClient:  vmClient,
			VMClient:       vmClient.Client,
			CredentialMode: check.CredentialModeGlobal,
			// Each check run gets its own cache
			Cache: cache.NewCheckCache(vmClient.Client),
		}

		if vcCredentials.componentScoped {
			vCenterInfo.CredentialMode = check.CredentialModeComponentScoped
			vCenterInfo.ComponentCredentials = c.connectComponentAccounts(ctx, vCenter, vcCredentials)
			for _, credentials := range vCenterInfo.ComponentCredentials {
				if credentials.GovmomiClient != nil {
					openedClients = append(openedClients, credentials.GovmomiClient)
				}
			}
			klog.V(2).Infof("Detected component-scoped vSphere credentials for %s", vCenter.VCenterIP)
		}

		vCenters[vCenterInfo.VCenterName] = &vCenterInfo
	}

	checkContext = &check.CheckContext{
		Context:  ctx,
		VMConfig: cfg,
		VCenters: vCenters,
	}

	return checkContext, nil
}

// vcenterCredentials holds the raw credentials read for one vCenter.
type vcenterCredentials struct {
	username        string
	password        string
	components      map[check.ComponentAccount]componentCredential
	componentErrors map[check.ComponentAccount]error
	componentScoped bool
}

type componentCredential struct {
	username   string
	password   string
	namespace  string
	secretName string
}

// isComponentScoped reports whether the component Secrets hold an account
// different from the detector's own. With global credentials the Cloud
// Credential Operator copies the same account into every component Secret, so
// equal usernames mean the cluster still uses global credentials.
func isComponentScoped(ownUsername string, components map[check.ComponentAccount]componentCredential) bool {
	for _, credentials := range components {
		if !strings.EqualFold(credentials.username, ownUsername) {
			return true
		}
	}
	return false
}

// connectComponentAccounts logs in with every available component credential so
// that the canonical vCenter username and an authorization manager are
// available to the privilege checks. A failure is recorded per account instead
// of aborting the whole check run, so the finding is reported by the check that
// owns the account.
func (c *vSphereChecker) connectComponentAccounts(ctx context.Context, vCenter *vspherecfg.VirtualCenterConfig, vcCredentials *vcenterCredentials) map[check.ComponentAccount]*check.ComponentAccountCredentials {
	accounts := make(map[check.ComponentAccount]*check.ComponentAccountCredentials)
	for account, credentials := range vcCredentials.components {
		client, err := newVimClient(ctx, vCenter, credentials.username, credentials.password)
		if err != nil {
			componentCredentialErrorMetric.WithLabelValues(string(account), "InvalidCredentials").Set(1)
			accounts[account] = &check.ComponentAccountCredentials{
				Err: fmt.Errorf("failed to connect with %s credentials (secret %s/%s): %v", account, credentials.namespace, credentials.secretName, err),
			}
			continue
		}

		user, err := session.NewManager(client.Client).UserSession(ctx)
		if err != nil {
			componentCredentialErrorMetric.WithLabelValues(string(account), "InvalidSession").Set(1)
			if logoutErr := client.Logout(ctx); logoutErr != nil {
				log.Logf("Failed to logout %s account after user session error: %v", account, logoutErr)
			}
			accounts[account] = &check.ComponentAccountCredentials{
				Err: fmt.Errorf("failed to get %s user session (secret %s/%s): %v", account, credentials.namespace, credentials.secretName, err),
			}
			continue
		}
		if user == nil {
			componentCredentialErrorMetric.WithLabelValues(string(account), "InvalidSession").Set(1)
			if logoutErr := client.Logout(ctx); logoutErr != nil {
				log.Logf("Failed to logout %s account after empty user session: %v", account, logoutErr)
			}
			accounts[account] = &check.ComponentAccountCredentials{
				Err: fmt.Errorf("failed to get %s user session (secret %s/%s): empty session", account, credentials.namespace, credentials.secretName),
			}
			continue
		}

		klog.V(2).Infof("Connected to %s as %s for %s account (secret %s/%s)", vCenter.VCenterIP, user.UserName, account, credentials.namespace, credentials.secretName)
		accounts[account] = &check.ComponentAccountCredentials{
			Username:      user.UserName,
			AuthManager:   object.NewAuthorizationManager(client.Client),
			GovmomiClient: client,
		}
	}
	for account, err := range vcCredentials.componentErrors {
		componentCredentialErrorMetric.WithLabelValues(string(account), "InvalidSecret").Set(1)
		accounts[account] = &check.ComponentAccountCredentials{Err: err}
	}
	return accounts
}

func (c *vSphereChecker) getCredentials(vCenterAddress string) (string, string, error) {
	secret, err := c.controller.secretLister.Secrets(operatorNamespace).Get(cloudCredentialsSecretName)
	if err != nil {
		return "", "", err
	}
	return credentialsFromSecret(secret, vCenterAddress)
}

// getComponentCredentials returns the account of a component from its Secret.
// A missing Secret is not an error: pre-TP clusters do not deliver component
// Secrets and fall back to global behavior. A Secret that exists but is
// malformed is reported to the caller:
//   - missing key or a half-filled username/password pair: err is set so the
//     owning account's checks report it,
//   - both username and password empty: treated as not present, so a
//     placeholder Secret does not flip the vCenter to component-scoped
//     validation.
func (c *vSphereChecker) getComponentCredentials(ref componentCredentialRef, vCenterAddress string) (string, string, bool, error) {
	var lister corelister.SecretLister
	switch ref.account {
	case check.AccountMachineManagement:
		lister = c.controller.machineAPISecretLister
	case check.AccountMachineConfigOperator:
		lister = c.controller.mcoSecretLister
	case check.AccountStorage:
		lister = c.controller.csiSecretLister
	default:
		return "", "", false, fmt.Errorf("unsupported component account %q", ref.account)
	}

	secret, err := lister.Secrets(ref.namespace).Get(ref.secretName)
	if apierrors.IsNotFound(err) {
		klog.V(4).Infof("Secret %s/%s not found, using global credentials", ref.namespace, ref.secretName)
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}

	username, password, err := credentialsFromSecret(secret, vCenterAddress)
	if err != nil {
		// The Secret exists but is malformed. Surface the namespace and Secret
		// name so the account's check can report a useful error.
		return "", "", false, fmt.Errorf("secret %s/%s: %v", ref.namespace, ref.secretName, err)
	}
	if username == "" && password == "" {
		// A placeholder Secret is treated as not present so it does not flip
		// the vCenter to component-scoped validation.
		klog.V(2).Infof("Ignoring empty %s credentials in %s/%s for vCenter %s", ref.account, ref.namespace, ref.secretName, vCenterAddress)
		return "", "", false, nil
	}
	if username == "" || password == "" {
		// A half-filled entry is malformed; report it through the owning
		// account instead of silently dropping it.
		return "", "", false, fmt.Errorf("secret %s/%s: incomplete credentials for vCenter %s: username or password is empty", ref.namespace, ref.secretName, vCenterAddress)
	}
	return username, password, true, nil
}

// credentialsFromSecret extracts the <vCenter>.username and <vCenter>.password
// pair from a credential Secret.
func credentialsFromSecret(secret *v1.Secret, vCenterAddress string) (string, string, error) {
	userKey := vCenterAddress + "." + "username"
	username, ok := secret.Data[userKey]
	if !ok {
		return "", "", fmt.Errorf("error parsing secret %q: key %q not found", secret.Name, userKey)
	}
	passwordKey := vCenterAddress + "." + "password"
	password, ok := secret.Data[passwordKey]
	if !ok {
		return "", "", fmt.Errorf("error parsing secret %q: key %q not found", secret.Name, passwordKey)
	}

	return string(username), string(password), nil
}

func (c *vSphereChecker) getVSphereConfig(ctx context.Context) (string, error) {
	infra, err := c.controller.infraLister.Get(infrastructureName)
	if err != nil {
		return "", err
	}
	if infra.Status.PlatformStatus == nil {
		return "", fmt.Errorf("unknown platform: infrastructure status.platformStatus is nil")
	}
	if infra.Status.PlatformStatus.Type != ocpv1.VSpherePlatformType {
		return "", fmt.Errorf("unsupported platform: %s", infra.Status.PlatformStatus.Type)
	}

	cloudConfigMap, err := c.controller.cloudConfigMapLister.ConfigMaps(util.CloudConfigNamespace).Get(infra.Spec.CloudConfig.Name)
	if err != nil {
		return "", fmt.Errorf("failed to get cluster config: %s", err)
	}

	cfgString, found := cloudConfigMap.Data[infra.Spec.CloudConfig.Key]
	if !found {
		return "", fmt.Errorf("cluster config %s/%s does not contain key %q", util.CloudConfigNamespace, infra.Spec.CloudConfig.Name, infra.Spec.CloudConfig.Key)
	}
	klog.V(4).Infof("Got ConfigMap %s/%s with config:\n%s", util.CloudConfigNamespace, infra.Spec.CloudConfig.Name, cfgString)

	return cfgString, nil
}

func (c *vSphereChecker) enqueueClusterChecks(checkContext *check.CheckContext, checkRunner *CheckThreadPool, resultCollector *ResultCollector) {
	for name, checkFunc := range c.controller.clusterChecks {
		name := name
		checkFunc := checkFunc
		checkRunner.RunGoroutine(checkContext.Context, func() {
			runSingleClusterCheck(checkContext, name, checkFunc, resultCollector)
		})
	}
}

func (c *vSphereChecker) enqueueNodeChecks(checkContext *check.CheckContext, checkRunner *CheckThreadPool, resultCollector *ResultCollector) error {
	nodes, err := c.controller.ListNodes(checkContext.Context)
	if err != nil {
		return err
	}

	for _, nodeCheck := range c.controller.nodeChecks {
		nodeCheck.StartCheck()
	}

	skippedNodes := 0
	for i := range nodes {
		node := nodes[i]
		// Run node checks only on nodes that are vSphere VMs. Other nodes
		// (e.g. bare metal compute nodes added to a mixed vSphere + bare
		// metal cluster) don't have a VM in vCenter, checking them would
		// only produce false failures.
		if !isVSphereNode(node) {
			skippedNodes++
			klog.V(4).Infof("Skipping node %s: not a vSphere VM (providerID %q)", node.Name, node.Spec.ProviderID)
			continue
		}
		c.enqueueSingleNodeChecks(checkContext, checkRunner, resultCollector, node)
	}
	if skippedNodes > 0 {
		klog.V(2).Infof("Skipped %d node(s) that are not vSphere VMs (no vsphere:// providerID)", skippedNodes)
	}
	return nil
}

// isVSphereNode returns true when the node is a vSphere VM, i.e. when the
// vSphere cloud provider initialized the node and set its provider ID to
// "vsphere://<VM UUID>". Nodes running on other platforms (e.g. bare metal
// compute nodes in a mixed vSphere + bare metal cluster) don't have this
// prefix and their VMs cannot be found in vCenter.
func isVSphereNode(node *v1.Node) bool {
	return strings.HasPrefix(node.Spec.ProviderID, "vsphere://")
}

func (c *vSphereChecker) enqueueSingleNodeChecks(checkContext *check.CheckContext, checkRunner *CheckThreadPool, resultCollector *ResultCollector, node *v1.Node) {
	// Run a go routine that reads VM from vSphere and schedules separate goroutines for each check.
	checkRunner.RunGoroutine(checkContext.Context, func() {
		// Try to get VM
		vm, err := getVM(checkContext, node)
		if err != nil {
			// mark all checks as failed
			for _, check := range c.controller.nodeChecks {
				res := checkResult{
					Name:  check.Name(),
					Error: err,
				}
				resultCollector.AddResult(res)
			}
			return
		}

		// We got the VM, enqueue all node checks
		for i := range c.controller.nodeChecks {
			check := c.controller.nodeChecks[i]
			klog.V(4).Infof("Adding node check %s:%s", node.Name, check.Name())
			runSingleNodeSingleCheck(checkContext, resultCollector, node, vm, check)
		}
	})
}

func runSingleClusterCheck(checkContext *check.CheckContext, name string, checkFunc check.ClusterCheck, resultCollector *ResultCollector) {
	res := checkResult{
		Name: name,
	}
	klog.V(4).Infof("%s starting", name)
	err := checkFunc(checkContext)
	if err != nil {
		res.Error = err
		clusterCheckErrrorMetric.WithLabelValues(name).Set(1)
		klog.V(2).Infof("%s failed: %s", name, err)
	} else {
		clusterCheckErrrorMetric.WithLabelValues(name).Set(0)
		klog.V(2).Infof("%s passed", name)
	}
	clusterCheckTotalMetric.WithLabelValues(name).Inc()
	resultCollector.AddResult(res)
}

func runSingleNodeSingleCheck(checkContext *check.CheckContext, resultCollector *ResultCollector, node *v1.Node, vm *mo.VirtualMachine, check check.NodeCheck) {
	name := check.Name()
	res := checkResult{
		Name: name,
	}
	klog.V(4).Infof("%s:%s starting ", name, node.Name)
	err := check.CheckNode(checkContext, node, vm)
	if err != nil {
		res.Error = err
		nodeCheckErrrorMetric.WithLabelValues(name, node.Name).Set(1)
		klog.V(2).Infof("%s:%s failed: %s", name, node.Name, err)
	} else {
		nodeCheckErrrorMetric.WithLabelValues(name, node.Name).Set(0)
		klog.V(2).Infof("%s:%s passed", name, node.Name)
	}
	nodeCheckTotalMetric.WithLabelValues(name, node.Name).Inc()
	resultCollector.AddResult(res)
}

func (c *vSphereChecker) finishNodeChecks(ctx *check.CheckContext) {
	for i := range c.controller.nodeChecks {
		check := c.controller.nodeChecks[i]
		check.FinishCheck(ctx)
	}
}

func getVM(checkContext *check.CheckContext, node *v1.Node) (*mo.VirtualMachine, error) {
	tctx, cancel := context.WithTimeout(checkContext.Context, *util.Timeout)
	defer cancel()

	if !isVSphereNode(node) {
		return nil, fmt.Errorf("node %s is not a vSphere VM (providerID %q)", node.Name, node.Spec.ProviderID)
	}

	vmUUID := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(node.Spec.ProviderID, "vsphere://")))
	if vmUUID == "" {
		return nil, fmt.Errorf("VMUUID is not set for node %s", node.Name)
	}

	vCenterInfo, err := check.GetVCenter(checkContext, node)
	if err != nil {
		return nil, fmt.Errorf("failed to find VM for node %s: %s", node.Name, err)
	}

	// Find VM reference in the datastore, by UUID
	s := object.NewSearchIndex(vCenterInfo.VMClient)

	// datacenter can be nil...
	svm, err := s.FindByUuid(tctx, nil, vmUUID, true, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to find VM by UUID %s: %s", vmUUID, err)
	}

	if svm == nil {
		return nil, fmt.Errorf("failed to find VM by UUID %s", vmUUID)
	}

	// Find VM properties
	vm := object.NewVirtualMachine(vCenterInfo.VMClient, svm.Reference())

	var o mo.VirtualMachine
	tctx, cancel = context.WithTimeout(checkContext.Context, *util.Timeout)
	defer cancel()
	err = vm.Properties(tctx, vm.Reference(), check.NodeProperties, &o)
	if err != nil {
		return nil, fmt.Errorf("failed to load VM %s: %s", node.Name, err)
	}

	return &o, nil
}

func parseConfig(data string) (*util.VSphereConfig, error) {
	cfg := &util.VSphereConfig{}
	err := cfg.LoadConfig(data)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

func newClient(ctx context.Context, cfg *vspherecfg.VirtualCenterConfig, username, password string) (*govmomi.Client, *rest.Client, error) {
	client, err := newVimClient(ctx, cfg, username, password)
	if err != nil {
		return nil, nil, err
	}

	tctx, cancel := context.WithTimeout(ctx, *util.Timeout)
	defer cancel()
	restClient := rest.NewClient(client.Client)
	if err := restClient.Login(tctx, url.UserPassword(username, password)); err != nil {
		if logoutErr := client.Logout(context.TODO()); logoutErr != nil {
			log.Logf("Failed to logout after REST login failure: %v", logoutErr)
		}
		return nil, nil, fmt.Errorf("unable to login to vCenter REST API: %w", err)
	}

	return client, restClient, nil
}

// newVimClient creates a SOAP client and logs in with the given credentials.
func newVimClient(ctx context.Context, cfg *vspherecfg.VirtualCenterConfig, username, password string) (*govmomi.Client, error) {
	serverAddress := cfg.VCenterIP
	serverURL, err := soap.ParseURL(serverAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to parse config file: %s", err)
	}

	insecure := cfg.InsecureFlag

	tctx, cancel := context.WithTimeout(ctx, *util.Timeout)
	defer cancel()
	klog.V(4).Infof("Connecting to %s as %s, insecure %t", serverAddress, username, insecure)

	// Set user to nil there for prevent login during client creation.
	// See https://github.com/vmware/govmomi/blob/master/client.go#L91
	serverURL.User = nil
	client, err := govmomi.NewClient(tctx, serverURL, insecure)

	if err != nil {
		return nil, err
	}

	// Set up user agent before login for being able to track vpdo component in vcenter sessions list
	vpdVersion := version.Get()
	client.UserAgent = fmt.Sprintf("vsphere-problem-detector/%s", vpdVersion)

	if err := client.Login(tctx, url.UserPassword(username, password)); err != nil {
		return nil, fmt.Errorf("unable to login to vCenter: %w", err)
	}

	return client, nil
}

// isValidvCenterUsernameWithDomain checks whether username is valid or not.
// vSphere considers the username invalid if it does not contain a fully qualified domain name.
// This function was taken from the CSI driver code:
// Take from https://github.com/kubernetes-sigs/vsphere-csi-driver/blob/a7e37ef11bad80693a250ab5a815b527d99e3401/pkg/common/config/config.go#L326-L336
func isValidvCenterUsernameWithDomain(username string) bool {
	regex := `^(?:[a-zA-Z0-9.-]+\\[a-zA-Z0-9._-]+|[a-zA-Z0-9._-]+@[a-zA-Z0-9.-]+)$`
	match, _ := regexp.MatchString(regex, username)
	return match
}
