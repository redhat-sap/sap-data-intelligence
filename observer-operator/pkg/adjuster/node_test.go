package adjuster

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	operatorv1 "github.com/openshift/api/config/v1"
	openshiftimagev1 "github.com/openshift/api/image/v1"
	configv1 "github.com/openshift/machine-config-operator/pkg/apis/machineconfiguration.openshift.io/v1"
	sdiv1alpha1 "github.com/redhat-sap/sap-data-intelligence/observer-operator/api/v1alpha1"
	"github.com/redhat-sap/sap-data-intelligence/observer-operator/pkg/version"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testVersion = "0.1.42-test"

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(rbacv1.AddToScheme(scheme))
	utilruntime.Must(openshiftimagev1.AddToScheme(scheme))
	utilruntime.Must(operatorv1.AddToScheme(scheme))
	utilruntime.Must(configv1.AddToScheme(scheme))
	utilruntime.Must(sdiv1alpha1.AddToScheme(scheme))
	return scheme
}

func testObserver() *sdiv1alpha1.SDIObserver {
	return &sdiv1alpha1.SDIObserver{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sdiobserver-sample",
			Namespace: "openshift-operators",
		},
		Spec: sdiv1alpha1.SDIObserverSpec{
			ManageSDINodeConfig: true,
			SDINamespace:        "sdi",
			SLCBNamespace:       "sap-slcbridge",
		},
	}
}

// mcoStubMapper only knows the machineconfiguration.openshift.io kinds and
// returns NoKindMatchError for everything else, like the discovery client on a
// cluster without the Machine Config Operator would.
type mcoStubMapper struct {
	meta.RESTMapper
}

func (mcoStubMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if gk.Group == configv1.SchemeGroupVersion.Group {
		return &meta.RESTMapping{
			GroupVersionKind: configv1.SchemeGroupVersion.WithKind(gk.Kind),
		}, nil
	}
	return nil, &meta.NoKindMatchError{GroupKind: gk, SearchedVersions: versions}
}

// TestAdjustSDINodes_NoMachineConfigOperator verifies that on clusters without
// the machineconfiguration.openshift.io API (e.g. ROKS / hosted control
// planes) reconciliation degrades gracefully to the sdi-node-configurator
// DaemonSet instead of failing, and that all resources are created in the
// observer namespace with correct owner references and version stamping.
func TestAdjustSDINodes_NoMachineConfigOperator(t *testing.T) {
	version.Version = testVersion
	t.Cleanup(func() { version.Version = "unknown" })

	scheme := testScheme(t)
	// Default (empty) REST mapper: no machineconfig kinds are known, like on
	// a cluster without the Machine Config Operator CRDs.
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	obs := testObserver()
	adj := New(obs.Name, obs.Namespace, fakeClient, scheme, logr.Discard())

	if err := adj.AdjustSDINodes(obs, context.Background()); err != nil {
		t.Fatalf("expected graceful fallback without error, got %v", err)
	}

	// All node-configurator resources must exist in the observer namespace.
	daemonSet := &appsv1.DaemonSet{}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi-node-configurator", Namespace: obs.Namespace}, daemonSet); err != nil {
		t.Fatalf("DaemonSet not created in namespace %s: %v", obs.Namespace, err)
	}
	assertDaemonSetContent(t, daemonSet, "ocp-tools:latest")
	if len(daemonSet.OwnerReferences) == 0 {
		t.Error("DaemonSet has no owner reference to the SDIObserver")
	}

	serviceAccount := &corev1.ServiceAccount{}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi-node-configurator", Namespace: obs.Namespace}, serviceAccount); err != nil {
		t.Fatalf("ServiceAccount not created in namespace %s: %v", obs.Namespace, err)
	}

	imageStream := &openshiftimagev1.ImageStream{}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "ocp-tools", Namespace: obs.Namespace}, imageStream); err != nil {
		t.Fatalf("ImageStream not created in namespace %s: %v", obs.Namespace, err)
	}

	role := &rbacv1.Role{}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi-node-configurator", Namespace: obs.Namespace}, role); err != nil {
		t.Fatalf("Role not created in namespace %s: %v", obs.Namespace, err)
	}

	roleBinding := &rbacv1.RoleBinding{}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi-node-configurator", Namespace: obs.Namespace}, roleBinding); err != nil {
		t.Fatalf("RoleBinding not created in namespace %s: %v", obs.Namespace, err)
	}
	if len(roleBinding.Subjects) != 1 {
		t.Fatalf("expected exactly one RoleBinding subject, got %d", len(roleBinding.Subjects))
	}
	if roleBinding.Subjects[0].Namespace != obs.Namespace {
		t.Errorf("RoleBinding subject namespace = %q, want %q", roleBinding.Subjects[0].Namespace, obs.Namespace)
	}

	// The DaemonSet must be idempotent: a second reconcile must not fail.
	if err := adj.AdjustSDINodes(obs, context.Background()); err != nil {
		t.Fatalf("second reconcile failed: %v", err)
	}
}

// assertDaemonSetContent verifies the version stamping and container images of
// the created sdi-node-configurator DaemonSet.
func assertDaemonSetContent(t *testing.T, daemonSet *appsv1.DaemonSet, wantImage string) {
	t.Helper()

	if v, ok := daemonSet.Labels["sdi-observer/version"]; !ok || v != testVersion {
		t.Errorf("DaemonSet is missing stamped sdi-observer/version label (got %q)", v)
	}

	for i := range daemonSet.Spec.Template.Spec.Containers {
		container := &daemonSet.Spec.Template.Spec.Containers[i]
		if container.Image != wantImage {
			t.Errorf("container %s image = %q, want %q", container.Name, container.Image, wantImage)
		}
	}

	initContainer := -1
	for i := range daemonSet.Spec.Template.Spec.InitContainers {
		if daemonSet.Spec.Template.Spec.InitContainers[i].Name == "sdi-node-configurator" {
			initContainer = i
		}
	}
	if initContainer == -1 {
		t.Fatal("sdi-node-configurator init container not found")
	}
	init := &daemonSet.Spec.Template.Spec.InitContainers[initContainer]
	if init.Image != wantImage {
		t.Errorf("init container image = %q, want %q", init.Image, wantImage)
	}
	foundEnv := false
	for _, env := range init.Env {
		if env.Name == "SDI_OBSERVER_VERSION" {
			foundEnv = true
			if env.Value != testVersion {
				t.Errorf("SDI_OBSERVER_VERSION = %q, want %q", env.Value, testVersion)
			}
		}
	}
	if !foundEnv {
		t.Error("SDI_OBSERVER_VERSION env var not injected into the init container")
	}
}

// TestAdjustSDINodes_WithMachineConfigOperator verifies the regular path on
// clusters that serve the machineconfiguration.openshift.io API and run the
// machine-config ClusterOperator.
func TestAdjustSDINodes_WithMachineConfigOperator(t *testing.T) {
	scheme := testScheme(t)
	machineConfig := &operatorv1.ClusterOperator{ObjectMeta: metav1.ObjectMeta{Name: "machine-config"}}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mcoStubMapper{}).
		WithObjects(machineConfig).
		Build()

	obs := testObserver()
	adj := New(obs.Name, obs.Namespace, fakeClient, scheme, logr.Discard())

	if err := adj.AdjustSDINodes(obs, context.Background()); err != nil {
		t.Fatalf("reconciliation failed: %v", err)
	}

	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "75-worker-sap-data-intelligence"}, &configv1.MachineConfig{}); err != nil {
		t.Errorf("MachineConfig not created: %v", err)
	}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi-pids-limit"}, &configv1.KubeletConfig{}); err != nil {
		t.Errorf("KubeletConfig not created: %v", err)
	}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi"}, &configv1.MachineConfigPool{}); err != nil {
		t.Errorf("MachineConfigPool not created: %v", err)
	}

	// The DaemonSet fallback must not be used on MCO clusters.
	daemonSet := &appsv1.DaemonSet{}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi-node-configurator", Namespace: obs.Namespace}, daemonSet); err == nil {
		t.Error("sdi-node-configurator DaemonSet must not be created on clusters with the Machine Config Operator")
	}
}

// TestAdjustSDINodes_MissingClusterOperatorFallsBack verifies that a cluster
// serving the machineconfiguration.openshift.io API without the machine-config
// ClusterOperator also falls back to the DaemonSet.
func TestAdjustSDINodes_MissingClusterOperatorFallsBack(t *testing.T) {
	scheme := testScheme(t)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(mcoStubMapper{}).
		Build()

	obs := testObserver()
	adj := New(obs.Name, obs.Namespace, fakeClient, scheme, logr.Discard())

	if err := adj.AdjustSDINodes(obs, context.Background()); err != nil {
		t.Fatalf("expected graceful fallback without error, got %v", err)
	}

	daemonSet := &appsv1.DaemonSet{}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi-node-configurator", Namespace: obs.Namespace}, daemonSet); err != nil {
		t.Errorf("DaemonSet not created in namespace %s: %v", obs.Namespace, err)
	}
}

// TestAdjustSDINodes_ResolveToolsImage verifies that the DaemonSet uses a
// concrete, pullable image reference on clusters that resolve the
// openshift/tools ImageStream (e.g. ROKS, where no controller processes the
// image.openshift.io/triggers annotation).
func TestAdjustSDINodes_ResolveToolsImage(t *testing.T) {
	version.Version = testVersion
	t.Cleanup(func() { version.Version = "unknown" })

	const toolsImage = "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:e8fe921198df62fc130ac54f14254194763a2ef55d9f4592a22e06d51ec5d3f5"
	scheme := testScheme(t)
	tools := &openshiftimagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift", Name: "tools"},
		Status: openshiftimagev1.ImageStreamStatus{
			Tags: []openshiftimagev1.NamedTagEventList{
				{
					Tag: "latest",
					Items: []openshiftimagev1.TagEvent{
						{DockerImageReference: toolsImage},
					},
				},
			},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tools).Build()

	obs := testObserver()
	adj := New(obs.Name, obs.Namespace, fakeClient, scheme, logr.Discard())

	if err := adj.AdjustSDINodes(obs, context.Background()); err != nil {
		t.Fatalf("reconciliation failed: %v", err)
	}

	daemonSet := &appsv1.DaemonSet{}
	if err := fakeClient.Get(ctx(), client.ObjectKey{Name: "sdi-node-configurator", Namespace: obs.Namespace}, daemonSet); err != nil {
		t.Fatalf("DaemonSet not created: %v", err)
	}
	assertDaemonSetContent(t, daemonSet, toolsImage)
}

func ctx() context.Context {
	return context.Background()
}
