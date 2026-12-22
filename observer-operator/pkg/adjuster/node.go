package adjuster

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"

	operatorv1 "github.com/openshift/api/config/v1"
	openshiftv1 "github.com/openshift/api/image/v1"
	configv1 "github.com/openshift/machine-config-operator/pkg/apis/machineconfiguration.openshift.io/v1"
	sdiv1alpha1 "github.com/redhat-sap/sap-data-intelligence/observer-operator/api/v1alpha1"
	"github.com/redhat-sap/sap-data-intelligence/observer-operator/assets"
	"github.com/redhat-sap/sap-data-intelligence/observer-operator/pkg/version"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (a *Adjuster) AdjustSDINodes(obs *sdiv1alpha1.SDIObserver, ctx context.Context) error {
	// Clusters without the Machine Config Operator (e.g. Red Hat OpenShift on
	// IBM Cloud / ROKS or other hosted control planes) do not serve the
	// machineconfiguration.openshift.io API, so MachineConfig/KubeletConfig
	// objects cannot be used. Fall back to the privileged
	// sdi-node-configurator DaemonSet, which loads the required kernel modules
	// on every SDI node. No KubeletConfig is needed on such clusters (ROKS
	// sets podPidsLimit high by default).
	mcoAPIAvailable, err := a.isMachineConfigAPIAvailable()
	if err != nil {
		return err
	}
	if !mcoAPIAvailable {
		a.logger.Info("The machineconfiguration.openshift.io API is not served by this cluster " +
			"(no Machine Config Operator, e.g. ROKS or hosted control planes). " +
			"Using the sdi-node-configurator DaemonSet for the node configuration.")
		return a.createDaemonSetResources(ctx, obs)
	}

	// Some clusters serve the machineconfiguration.openshift.io API but do not
	// run the Machine Config Operator itself. Detect this via the
	// machine-config ClusterOperator and fall back to the DaemonSet as well.
	if err := a.checkClusterOperator(ctx, "machine-config"); err != nil {
		if errors.IsNotFound(err) {
			a.logger.Info("ClusterOperator machine-config does not exist. Using daemonset for the node configuration.")
			return a.createDaemonSetResources(ctx, obs)
		}
		return err
	}
	a.logger.Info("ClusterOperator machine-config exists. Using MachineConfig and KubeletConfig.")

	if err := a.ensureMachineConfig(ctx); err != nil {
		return err
	}
	if err := a.ensureKubeletConfig(ctx); err != nil {
		return err
	}
	if err := a.ensureObsoleteContainerRuntimeConfig(ctx); err != nil {
		return err
	}
	if err := a.ensureMachineConfigPool(ctx); err != nil {
		return err
	}

	return nil
}

// isMachineConfigAPIAvailable reports whether the machineconfiguration.openshift.io
// API (the Machine Config Operator CRDs) is served by the cluster. It returns
// false without error when the CRDs are absent (e.g. ROKS / hosted control
// planes), which is a supported configuration handled via the
// sdi-node-configurator DaemonSet.
func (a *Adjuster) isMachineConfigAPIAvailable() (bool, error) {
	machineConfigGroupKind := schema.GroupKind{
		Group: configv1.SchemeGroupVersion.Group,
		Kind:  "MachineConfig",
	}
	_, err := a.Client.RESTMapper().RESTMapping(machineConfigGroupKind, configv1.SchemeGroupVersion.Version)
	if err == nil {
		return true, nil
	}
	if isNoMatchError(err) {
		return false, nil
	}
	return false, fmt.Errorf("unable to check the availability of the %s API: %w", configv1.SchemeGroupVersion, err)
}

// isNoMatchError reports whether the error indicates that no REST mapping
// exists for the requested kind, i.e. the CRD is not served by the cluster.
// Unlike meta.IsNoMatchError it also unwraps wrapped errors.
func isNoMatchError(err error) bool {
	var noKindMatch *meta.NoKindMatchError
	if stderrors.As(err, &noKindMatch) {
		return true
	}
	var noResourceMatch *meta.NoResourceMatchError
	return stderrors.As(err, &noResourceMatch)
}

func (a *Adjuster) checkClusterOperator(ctx context.Context, name string) error {
	if err := a.Client.Get(ctx, client.ObjectKey{Name: name}, &operatorv1.ClusterOperator{}); err != nil {
		return err
	}
	return nil
}

func (a *Adjuster) createDaemonSetResources(ctx context.Context, obs *sdiv1alpha1.SDIObserver) error {
	// Resolve a concrete, pullable image for the CLI tools container used by
	// the sdi-node-configurator DaemonSet. See resolveToolsImage for why this
	// is needed.
	toolsImage, err := a.resolveToolsImage(ctx)
	if err != nil {
		return err
	}

	resources := []struct {
		Name string
		Obj  client.Object
	}{
		{"sdi-node-configurator", assets.GetServiceAccountFromFile("manifests/node-configurator/serviceaccount.yaml")()},
		{"ocp-tools", assets.GetImageStreamFromFile("manifests/node-configurator/imagestream.yaml")()},
		{"sdi-node-configurator", assets.GetDaemonSetFromFile("manifests/node-configurator/daemonset.yaml")()},
		{"sdi-node-configurator", assets.GetRoleFromFile("manifests/node-configurator/role.yaml")()},
		{"sdi-node-configurator", assets.GetRoleBindingFromFile("manifests/node-configurator/rolebinding.yaml")()},
	}

	for _, resource := range resources {
		a.prepareNodeConfiguratorResource(resource.Obj, obs.Namespace, toolsImage)
		if err := a.ensureResource(ctx, obs, resource.Name, obs.Namespace, resource.Obj); err != nil {
			return err
		}
	}
	return nil
}

// resolveToolsImage returns a concrete, pullable reference for the CLI tools
// image used by the sdi-node-configurator DaemonSet.
//
// The DaemonSet asset references the image indirectly via the local ocp-tools
// ImageStream and an image.openshift.io/triggers annotation. Clusters running
// the openshift-controller-manager rewrite that reference automatically, but
// clusters without it (e.g. ROKS or other hosted control planes) never resolve
// the bare "ocp-tools:latest" reference, and the kubelet then fails to pull it
// from docker.io. On those clusters resolve the upstream openshift/tools
// ImageStreamTag instead and use its concrete reference directly.
//
// An empty string is returned when the reference cannot be resolved, keeping
// the original imagestream-based reference for clusters where it works.
func (a *Adjuster) resolveToolsImage(ctx context.Context) (string, error) {
	tools := &openshiftv1.ImageStream{}
	if err := a.Client.Get(ctx, client.ObjectKey{Namespace: "openshift", Name: "tools"}, tools); err != nil {
		if errors.IsNotFound(err) {
			a.logger.V(1).Info("ImageStream openshift/tools does not exist. Keeping the imagestream reference for the node-configurator image.")
			return "", nil
		}
		return "", err
	}

	for _, tag := range tools.Status.Tags {
		if tag.Tag != "latest" {
			continue
		}
		for _, item := range tag.Items {
			if item.DockerImageReference != "" {
				return item.DockerImageReference, nil
			}
		}
	}
	a.logger.V(1).Info("ImageStream openshift/tools has no resolved latest tag. Keeping the imagestream reference for the node-configurator image.")
	return "", nil
}

// prepareNodeConfiguratorResource adapts an embedded node-configurator asset
// for the given namespace: the assets are namespace-agnostic, so the target
// namespace is set here, the RoleBinding subject is pointed at that same
// namespace, and the current operator version is stamped on the resource.
// toolsImage (when non-empty) replaces the ocp-tools imagestream reference in
// the DaemonSet with a concrete, pullable image.
func (a *Adjuster) prepareNodeConfiguratorResource(obj client.Object, namespace, toolsImage string) {
	metaObj, ok := obj.(metav1.Object)
	if !ok {
		return
	}
	metaObj.SetNamespace(namespace)

	labels := metaObj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels["sdi-observer/version"] = version.Version
	metaObj.SetLabels(labels)

	switch t := obj.(type) {
	case *rbacv1.RoleBinding:
		// The RoleBinding must reference the ServiceAccount in the namespace
		// where the DaemonSet runs, not a hard-coded one.
		for i := range t.Subjects {
			if t.Subjects[i].Kind == rbacv1.ServiceAccountKind {
				t.Subjects[i].Namespace = namespace
			}
		}
	case *appsv1.DaemonSet:
		for i := range t.Spec.Template.Spec.Containers {
			container := &t.Spec.Template.Spec.Containers[i]
			if toolsImage != "" {
				container.Image = toolsImage
			}
		}
		for i := range t.Spec.Template.Spec.InitContainers {
			container := &t.Spec.Template.Spec.InitContainers[i]
			if toolsImage != "" {
				container.Image = toolsImage
			}
			if container.Name != "sdi-node-configurator" {
				continue
			}
			container.Env = append(container.Env, corev1.EnvVar{
				Name:  "SDI_OBSERVER_VERSION",
				Value: version.Version,
			})
		}
	}
}

func (a *Adjuster) ensureResource(ctx context.Context, obs *sdiv1alpha1.SDIObserver, name, namespace string, resource client.Object) error {
	if err := ctrl.SetControllerReference(obs, resource, a.Scheme); err != nil {
		return err
	}

	err := a.Client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, resource)
	if err == nil {
		return nil
	}
	if !errors.IsNotFound(err) {
		return err
	}

	a.logger.Info(fmt.Sprintf("%s %s does not exist, creating it.", resource.GetObjectKind().GroupVersionKind().Kind, name))
	if err := a.Client.Create(ctx, resource); err != nil {
		return err
	}
	return nil
}

func (a *Adjuster) ensureMachineConfig(ctx context.Context) error {
	return a.ensureSpecificMachineConfig(ctx, "75-worker-sap-data-intelligence", assets.GetMachineConfigFromFile("manifests/machineconfiguration/machineconfig-sdi-load-kernel-modules.yaml"))
}

func (a *Adjuster) ensureKubeletConfig(ctx context.Context) error {
	return a.ensureSpecificKubeletConfig(ctx, "sdi-pids-limit", assets.GetKubeletConfigFromFile("manifests/machineconfiguration/kubeletconfig-sdi-pid-limit.yaml"))
}

func (a *Adjuster) ensureSpecificMachineConfig(ctx context.Context, name string, getAsset func() client.Object) error {
	config := &configv1.MachineConfig{}
	err := a.Client.Get(ctx, client.ObjectKey{Name: name}, config)
	if err != nil && errors.IsNotFound(err) {
		a.logger.Info(fmt.Sprintf("%s %s does not exist, creating it.", config.GetObjectKind().GroupVersionKind().Kind, name))
		if err := a.Client.Create(ctx, getAsset()); err != nil {
			return fmt.Errorf("unable to create operand %s: %w", name, err)
		}
	} else if err != nil {
		return fmt.Errorf("unable to get operand %s: %w", name, err)
	}
	return nil
}

// Define a struct to unmarshal the Kubelet configuration from the RawExtension
type KubeletConfigData struct {
	PodPidsLimit int32 `json:"podPidsLimit"`
}

// ensureSpecificKubeletConfig checks if the KubeletConfig exists and if it needs updating.
func (a *Adjuster) ensureSpecificKubeletConfig(ctx context.Context, name string, getAsset func() client.Object) error {
	desiredConfig := getAsset().(*configv1.KubeletConfig)

	// Retrieve the existing KubeletConfig
	existingConfig := &configv1.KubeletConfig{}
	err := a.Client.Get(ctx, client.ObjectKey{Name: name}, existingConfig)
	if err != nil {
		if errors.IsNotFound(err) {
			// If the KubeletConfig does not exist, create it
			a.logger.Info(fmt.Sprintf("%s %s does not exist, creating it.", desiredConfig.GetObjectKind().GroupVersionKind().Kind, name))
			if err := a.Client.Create(ctx, desiredConfig); err != nil {
				return fmt.Errorf("unable to create operand %s: %w", name, err)
			}
			return nil
		}
		return fmt.Errorf("unable to get operand %s: %w", name, err)
	}

	// Unmarshal the existing KubeletConfig data
	var existingConfigData KubeletConfigData
	if err := json.Unmarshal(existingConfig.Spec.KubeletConfig.Raw, &existingConfigData); err != nil {
		return fmt.Errorf("unable to unmarshal existing KubeletConfig data: %w", err)
	}

	// Unmarshal the desired KubeletConfig data
	var desiredConfigData KubeletConfigData
	if err := json.Unmarshal(desiredConfig.Spec.KubeletConfig.Raw, &desiredConfigData); err != nil {
		return fmt.Errorf("unable to unmarshal desired KubeletConfig data: %w", err)
	}

	// Compare podPidsLimit values
	if existingConfigData.PodPidsLimit != desiredConfigData.PodPidsLimit {
		a.logger.Info(fmt.Sprintf("%s %s exists but podPidsLimit differs. Updating it.", existingConfig.GetObjectKind().GroupVersionKind().Kind, name))
		existingConfig.Spec.KubeletConfig = desiredConfig.Spec.KubeletConfig

		if err := a.Client.Update(ctx, existingConfig); err != nil {
			return fmt.Errorf("unable to update operand %s: %w", name, err)
		}
	} else {
		a.logger.Info(fmt.Sprintf("%s %s exists and podPidsLimit is up to date.", existingConfig.GetObjectKind().GroupVersionKind().Kind, name))
	}

	return nil
}

func (a *Adjuster) ensureObsoleteContainerRuntimeConfig(ctx context.Context) error {
	// Check and delete obsolete ContainerRuntimeConfig if it exists
	obsoleteConfig := &configv1.ContainerRuntimeConfig{}
	obsoleteConfigName := "sdi-pids-limit"
	err := a.Client.Get(ctx, client.ObjectKey{Name: obsoleteConfigName}, obsoleteConfig)
	if err != nil && errors.IsNotFound(err) {
		a.logger.Info(fmt.Sprintf("ContainerRuntimeConfig %s does not exist. No cleanup needed.", obsoleteConfigName))
		return nil
	} else if err != nil {
		return err
	}

	a.logger.Info(fmt.Sprintf("ContainerRuntimeConfig %s exists. Performing cleanup.", obsoleteConfigName))
	if err := a.Client.Delete(ctx, obsoleteConfig); err != nil {
		return err
	}
	return nil
}

func (a *Adjuster) ensureMachineConfigPool(ctx context.Context) error {
	pool := &configv1.MachineConfigPool{}
	poolName := "sdi"
	err := a.Client.Get(ctx, client.ObjectKey{Name: poolName}, pool)
	if err != nil && errors.IsNotFound(err) {
		a.logger.Info(fmt.Sprintf("MachineConfigPool %s does not exist, creating it.", poolName))
		poolAsset := assets.GetMachineConfigPoolFromFile("manifests/machineconfiguration/machineconfigpool-sdi.yaml")
		if err := a.Client.Create(ctx, poolAsset); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("unable to get operand machine config pool %s: %w", poolName, err)
	}
	return nil
}
