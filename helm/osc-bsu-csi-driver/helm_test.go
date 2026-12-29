package helm_test

import (
	"bufio"
	"errors"
	"io"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func getHelmSpecs(t *testing.T, vars ...string) []runtime.Object {
	t.Helper()
	vars = append(vars, "cloud.credentials.create=true", "cloud.credentials.accessKey=foo", "cloud.credentials.secretKey=bar")
	args := []string{"template", "--debug"}
	if len(vars) > 0 {
		args = append(args, "--set", strings.Join(vars, ","))
	}
	args = append(args, ".")
	cmd := exec.CommandContext(t.Context(), "helm", args...)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err, "helm stdout")
	err = cmd.Start()
	require.NoError(t, err, "helm start")
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = storagev1.AddToScheme(scheme)
	codecs := serializer.NewCodecFactory(scheme)
	decode := codecs.UniversalDeserializer().Decode

	var specs []runtime.Object
	r := yaml.NewYAMLReader(bufio.NewReader(stdout))
	for {
		buf, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err, "read yaml")
		spec, _, err := decode(buf, nil, nil)
		require.NoError(t, err, "decode yaml")
		specs = append(specs, spec)
	}
	err = cmd.Wait()
	require.NoError(t, err, "helm wait")
	return specs
}

func TestHelmTemplate(t *testing.T) {
	t.Run("The chart contains the right objects", func(t *testing.T) {
		specs := getHelmSpecs(t, "driver.enableVolumeSnapshot=true")
		require.Len(t, specs, 16)
		objs := map[string]int{}
		for _, obj := range specs {
			objs[reflect.TypeOf(obj).String()]++
		}
		assert.Equal(t, map[string]int{
			"*v1.CSIDriver":          1,
			"*v1.ClusterRole":        5,
			"*v1.ClusterRoleBinding": 5,
			"*v1.DaemonSet":          1,
			"*v1.Deployment":         1,
			"*v1.Secret":             1,
			"*v1.ServiceAccount":     2,
		}, objs)
	})
}

func TestHelmTemplate_Deployment(t *testing.T) {
	getDeployment := func(t *testing.T, vars ...string) *appsv1.Deployment {
		t.Helper()
		specs := getHelmSpecs(t, vars...)
		for _, obj := range specs {
			if dep, ok := obj.(*appsv1.Deployment); ok {
				return dep
			}
		}
		return nil
	}
	t.Run("The deployment has the right defaults", func(t *testing.T) {
		dep := getDeployment(t, "driver.enableVolumeSnapshot=true", "cloud.region=eu-west2")
		assert.Equal(t, int32(2), *dep.Spec.Replicas)
		require.Len(t, dep.Spec.Template.Spec.Containers, 6)
		manager := dep.Spec.Template.Spec.Containers[0]
		assert.Equal(t, "outscale/osc-bsu-csi-driver:v1.13.3@sha256:f79c23ea98830f940c57baa13693d9204fb4f9d4eb93a4473a203daab1f11da1", manager.Image)
		assert.Equal(t, []string{
			"controller",
			"--name=bsu.csi.outscale.com",
			"--endpoint=$(CSI_ENDPOINT)",
			"--v=3",
			"--iops-on-resize=tag",
			"--oapi-retry-wait-min=1s",
			"--oapi-retry-wait-max=30s",
			"--oapi-retry-count=5",
			"--http-endpoint=:8084",
		}, manager.Args)
		assert.Equal(t, []corev1.EnvVar{
			{Name: "CSI_ENDPOINT", Value: "unix:///var/lib/csi/sockets/pluginproxy/csi.sock"},
			{Name: "OSC_ACCESS_KEY", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					Name:     "osc-csi-bsu",
					Key:      "access_key",
					Optional: new(true),
				},
			}},
			{Name: "OSC_SECRET_KEY", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					Name:     "osc-csi-bsu",
					Key:      "secret_key",
					Optional: new(true),
				},
			}},
			{Name: "OSC_REGION", Value: "eu-west2"},
		}, manager.Env)
		assert.Equal(t, corev1.ResourceRequirements{
			Requests: nil,
			Limits:   nil,
		}, manager.Resources)
	})

	t.Run("Logging can be configured", func(t *testing.T) {
		dep := getDeployment(
			t,
			"driver.enableVolumeSnapshot=true",
			"driver.enableVolumeSnapshotExports=true",
			"logs.verbosity=5", "logs.format=json",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 7)
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "liveness-probe" {
				continue
			}
			assert.Contains(t, container.Args, "--v=5")
			assert.Contains(t, container.Args, "--logging-format=json")
		}
	})

	t.Run("Controller resources can be set", func(t *testing.T) {
		dep := getDeployment(t,
			"controller.resources.limits.memory=64Mi", "controller.resources.limits.cpu=10m",
			"controller.resources.requests.memory=96Mi", "controller.resources.requests.cpu=20m")
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name != "osc-plugin" {
				continue
			}
			assert.Equal(t, corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					"memory": resource.MustParse("96Mi"),
					"cpu":    resource.MustParse("20m"),
				},
				Limits: corev1.ResourceList{
					"memory": resource.MustParse("64Mi"),
					"cpu":    resource.MustParse("10m"),
				},
			}, container.Resources, container.Name)
		}
	})

	t.Run("Sidecar resources can be set globally", func(t *testing.T) {
		dep := getDeployment(t,
			"driver.enableVolumeSnapshot=true",
			"driver.enableVolumeSnapshotExports=true",
			"sidecars.resources.limits.memory=64Mi", "sidecars.resources.limits.cpu=10m",
			"sidecars.resources.requests.memory=96Mi", "sidecars.resources.requests.cpu=20m")
		require.Len(t, dep.Spec.Template.Spec.Containers, 7)
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "osc-plugin" {
				continue
			}
			assert.Equal(t, corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					"memory": resource.MustParse("96Mi"),
					"cpu":    resource.MustParse("20m"),
				},
				Limits: corev1.ResourceList{
					"memory": resource.MustParse("64Mi"),
					"cpu":    resource.MustParse("10m"),
				},
			}, container.Resources, container.Name)
		}
	})

	t.Run("imagePullPolicy is set", func(t *testing.T) {
		dep := getDeployment(
			t,
			"driver.enableVolumeSnapshot=true",
			"driver.enableVolumeSnapshotExports=true",
			"driver.imagePullPolicy=foo",
		)
		for _, container := range dep.Spec.Template.Spec.Containers {
			assert.Equal(t, corev1.PullPolicy("foo"), container.ImagePullPolicy)
		}
	})

	t.Run("Sidecar resources can be set individually", func(t *testing.T) {
		dep := getDeployment(
			t,
			"driver.enableVolumeSnapshot=true",
			"driver.enableVolumeSnapshotExports=true",

			"sidecars.provisioner.resources.limits.memory=65Mi", "sidecars.provisioner.resources.limits.cpu=11m",
			"sidecars.provisioner.resources.requests.memory=97Mi", "sidecars.provisioner.resources.requests.cpu=21m",

			"sidecars.attacher.resources.limits.memory=66Mi", "sidecars.attacher.resources.limits.cpu=12m",
			"sidecars.attacher.resources.requests.memory=98Mi", "sidecars.attacher.resources.requests.cpu=22m",

			"sidecars.snapshotter.resources.limits.memory=67Mi", "sidecars.snapshotter.resources.limits.cpu=13m",
			"sidecars.snapshotter.resources.requests.memory=99Mi", "sidecars.snapshotter.resources.requests.cpu=23m",

			"sidecars.resizer.resources.limits.memory=68Mi", "sidecars.resizer.resources.limits.cpu=14m",
			"sidecars.resizer.resources.requests.memory=100Mi", "sidecars.resizer.resources.requests.cpu=24m",

			"sidecars.exporter.resources.limits.memory=68Mi", "sidecars.exporter.resources.limits.cpu=14m",
			"sidecars.exporter.resources.requests.memory=100Mi", "sidecars.exporter.resources.requests.cpu=24m",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 7)
		container := dep.Spec.Template.Spec.Containers[1]
		assert.Equal(t, "csi-provisioner", container.Name)
		assert.Equal(t, corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				"memory": resource.MustParse("97Mi"),
				"cpu":    resource.MustParse("21m"),
			},
			Limits: corev1.ResourceList{
				"memory": resource.MustParse("65Mi"),
				"cpu":    resource.MustParse("11m"),
			},
		}, container.Resources, container.Name)

		container = dep.Spec.Template.Spec.Containers[2]
		assert.Equal(t, "csi-attacher", container.Name)
		assert.Equal(t, corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				"memory": resource.MustParse("98Mi"),
				"cpu":    resource.MustParse("22m"),
			},
			Limits: corev1.ResourceList{
				"memory": resource.MustParse("66Mi"),
				"cpu":    resource.MustParse("12m"),
			},
		}, container.Resources, container.Name)

		container = dep.Spec.Template.Spec.Containers[3]
		assert.Equal(t, "csi-snapshotter", container.Name)
		assert.Equal(t, corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				"memory": resource.MustParse("99Mi"),
				"cpu":    resource.MustParse("23m"),
			},
			Limits: corev1.ResourceList{
				"memory": resource.MustParse("67Mi"),
				"cpu":    resource.MustParse("13m"),
			},
		}, container.Resources, container.Name)

		container = dep.Spec.Template.Spec.Containers[4]
		assert.Equal(t, "osc-snapshot-exporter", container.Name)
		assert.Equal(t, corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				"memory": resource.MustParse("100Mi"),
				"cpu":    resource.MustParse("24m"),
			},
			Limits: corev1.ResourceList{
				"memory": resource.MustParse("68Mi"),
				"cpu":    resource.MustParse("14m"),
			},
		}, container.Resources, container.Name)

		container = dep.Spec.Template.Spec.Containers[5]
		assert.Equal(t, "csi-resizer", container.Name)
		assert.Equal(t, corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				"memory": resource.MustParse("100Mi"),
				"cpu":    resource.MustParse("24m"),
			},
			Limits: corev1.ResourceList{
				"memory": resource.MustParse("68Mi"),
				"cpu":    resource.MustParse("14m"),
			},
		}, container.Resources, container.Name)
	})

	t.Run("updateStrategy can be set", func(t *testing.T) {
		dep := getDeployment(
			t,
			"controller.updateStrategy.type=Recreate",
			"controller.updateStrategy.rollingUpdate.maxSurge=1",
			"controller.updateStrategy.rollingUpdate.maxUnavailable=20%",
		)
		assert.Equal(t, appsv1.DeploymentStrategy{
			Type: appsv1.RecreateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{
				MaxSurge:       new(intstr.FromInt(1)),
				MaxUnavailable: new(intstr.FromString("20%")),
			},
		},
			dep.Spec.Strategy)
	})

	t.Run("Sidecar kube api access is configured", func(t *testing.T) {
		dep := getDeployment(t,
			"driver.enableVolumeSnapshot=true")
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "osc-plugin" || container.Name == "liveness-probe" {
				continue
			}
			assert.Contains(t, container.Args, "--kube-api-qps=20", container.Name)
			assert.Contains(t, container.Args, "--kube-api-burst=100", container.Name)
		}
	})

	t.Run("Sidecar kube api access can be tuned", func(t *testing.T) {
		dep := getDeployment(t,
			"driver.enableVolumeSnapshot=true",
			"sidecars.kubeAPI.QPS=42", "sidecars.kubeAPI.burst=43")
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "osc-plugin" || container.Name == "liveness-probe" {
				continue
			}
			assert.Contains(t, container.Args, "--kube-api-qps=42", container.Name)
			assert.Contains(t, container.Args, "--kube-api-burst=43", container.Name)
		}
	})

	t.Run("Sidecar threads are configured", func(t *testing.T) {
		dep := getDeployment(t,
			"driver.enableVolumeSnapshot=true")
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "osc-plugin" || container.Name == "liveness-probe" {
				continue
			}
			if container.Name == "csi-resizer" {
				assert.Contains(t, container.Args, "--workers=100", container.Name)
			} else {
				assert.Contains(t, container.Args, "--worker-threads=100", container.Name)
			}
		}
	})

	t.Run("Sidecar threads can be tuned", func(t *testing.T) {
		dep := getDeployment(
			t,
			"driver.enableVolumeSnapshot=true",
			"sidecars.provisioner.workerThreads=42",
			"sidecars.attacher.workerThreads=43",
			"sidecars.snapshotter.workerThreads=44",
			"sidecars.resizer.workerThreads=45",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 6)
		containers := dep.Spec.Template.Spec.Containers
		assert.Contains(t, containers[1].Args, "--worker-threads=42", containers[1].Name)
		assert.Contains(t, containers[2].Args, "--worker-threads=43", containers[2].Name)
		assert.Contains(t, containers[3].Args, "--worker-threads=44", containers[3].Name)
		assert.Contains(t, containers[4].Args, "--workers=45", containers[4].Name)
	})

	t.Run("Sidecar timeout is configured", func(t *testing.T) {
		dep := getDeployment(t,
			"driver.enableVolumeSnapshot=true")
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "osc-plugin" || container.Name == "liveness-probe" {
				continue
			}
			assert.Contains(t, container.Args, "--timeout=5m", container.Name)
		}
	})

	t.Run("Sidecar timeout can be tuned", func(t *testing.T) {
		dep := getDeployment(
			t,
			"driver.enableVolumeSnapshot=true",
			"sidecars.timeout=10m",
		)
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "osc-plugin" || container.Name == "liveness-probe" {
				continue
			}
			assert.Contains(t, container.Args, "--timeout=10m", container.Name)
		}
	})

	t.Run("VolumeAttributesClass feature gate is not configured for current versions", func(t *testing.T) {
		dep := getDeployment(t,
			"driver.enableVolumeAttributesClass=true")
		for _, container := range dep.Spec.Template.Spec.Containers {
			assert.NotContains(t, container.Args, "--feature-gates=VolumeAttributesClass=true", container.Name)
		}
	})

	t.Run("VolumeAttributesClass feature gate is configured for old versions", func(t *testing.T) {
		dep := getDeployment(t,
			"driver.enableVolumeAttributesClass=true",
			"driver.enableVolumeAttributesClass=true",
			"sidecars.resizer.tag=v1.99.99",
			"sidecars.provisioner.tag=v5.99.99",
		)
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name != "csi-resizer" && container.Name != "csi-provisioner" {
				continue
			}
			assert.Contains(t, container.Args, "--feature-gates=VolumeAttributesClass=true", container.Name)
		}
	})

	t.Run("Read interval flag is not added for old versions", func(t *testing.T) {
		dep := getDeployment(
			t,
			"driver.tag=v1.13.3@sha256:foo",
		)
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name != "osc-plugin" {
				continue
			}
			assert.NotContains(t, container.Args, "--oapi-read-interval=2s", container.Name)
		}
	})
	t.Run("Read interval flag is added for new versions", func(t *testing.T) {
		dep := getDeployment(
			t,
			"driver.tag=v1.13.4@sha256:foo",
		)
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name != "osc-plugin" {
				continue
			}
			assert.Contains(t, container.Args, "--oapi-read-interval=2s", container.Name)
		}
	})
}

func TestHelmTemplate_DaemonSet(t *testing.T) {
	getDaemonSet := func(t *testing.T, vars ...string) *appsv1.DaemonSet {
		t.Helper()
		specs := getHelmSpecs(t, vars...)
		for _, obj := range specs {
			if dep, ok := obj.(*appsv1.DaemonSet); ok {
				return dep
			}
		}
		return nil
	}
	t.Run("The daemonset has the right defaults", func(t *testing.T) {
		dep := getDaemonSet(t)
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		manager := dep.Spec.Template.Spec.Containers[0]
		assert.Equal(t, "outscale/osc-bsu-csi-driver:v1.13.3@sha256:f79c23ea98830f940c57baa13693d9204fb4f9d4eb93a4473a203daab1f11da1", manager.Image)
		assert.Equal(t, []string{
			"node",
			"--name=bsu.csi.outscale.com",
			"--endpoint=$(CSI_ENDPOINT)",
			"--v=3",
			"--http-endpoint=:8084",
		}, manager.Args)
		assert.Equal(t, []corev1.EnvVar{
			{Name: "CSI_ENDPOINT", Value: "unix:/csi/csi.sock"},
			{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "spec.nodeName",
				},
			}},
		}, manager.Env)
		assert.Equal(t, corev1.ResourceRequirements{
			Requests: nil,
			Limits:   nil,
		}, manager.Resources)
		assert.Equal(t, &corev1.SecurityContext{
			ReadOnlyRootFilesystem:   new(false),
			Privileged:               new(true),
			AllowPrivilegeEscalation: new(true),
			SeccompProfile: &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeUnconfined,
			},
		}, manager.SecurityContext)
	})

	t.Run("MAX_BSU_VOLUMES can be set", func(t *testing.T) {
		dep := getDaemonSet(t, "driver.maxBsuVolumes=39")
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		manager := dep.Spec.Template.Spec.Containers[0]
		assert.Equal(t, []corev1.EnvVar{
			{Name: "CSI_ENDPOINT", Value: "unix:/csi/csi.sock"},
			{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "spec.nodeName",
				},
			}},
			{Name: "MAX_BSU_VOLUMES", Value: "39"},
		}, manager.Env)
		assert.Equal(t, corev1.ResourceRequirements{
			Requests: nil,
			Limits:   nil,
		}, manager.Resources)
	})

	t.Run("Node resources can be set", func(t *testing.T) {
		dep := getDaemonSet(t,
			"driver.enableVolumeSnapshot=true",
			"node.resources.limits.memory=64Mi", "node.resources.limits.cpu=10m",
			"node.resources.requests.memory=96Mi", "node.resources.requests.cpu=20m")
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name != "osc-plugin" {
				continue
			}
			assert.Equal(t, corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					"memory": resource.MustParse("96Mi"),
					"cpu":    resource.MustParse("20m"),
				},
				Limits: corev1.ResourceList{
					"memory": resource.MustParse("64Mi"),
					"cpu":    resource.MustParse("10m"),
				},
			}, container.Resources, container.Name)
		}
	})

	t.Run("imagePullPolicy is set", func(t *testing.T) {
		dep := getDaemonSet(
			t,
			"driver.imagePullPolicy=foo",
		)
		for _, container := range dep.Spec.Template.Spec.Containers {
			assert.Equal(t, corev1.PullPolicy("foo"), container.ImagePullPolicy)
		}
	})

	t.Run("Sidecar resources can be set globally", func(t *testing.T) {
		dep := getDaemonSet(t,
			"driver.enableVolumeSnapshot=true",
			"sidecars.resources.limits.memory=64Mi", "sidecars.resources.limits.cpu=10m",
			"sidecars.resources.requests.memory=96Mi", "sidecars.resources.requests.cpu=20m")
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		for _, container := range dep.Spec.Template.Spec.Containers {
			if container.Name == "osc-plugin" {
				continue
			}
			assert.Equal(t, corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					"memory": resource.MustParse("96Mi"),
					"cpu":    resource.MustParse("20m"),
				},
				Limits: corev1.ResourceList{
					"memory": resource.MustParse("64Mi"),
					"cpu":    resource.MustParse("10m"),
				},
			}, container.Resources, container.Name)
		}
	})

	t.Run("Additional args can be set", func(t *testing.T) {
		dep := getDaemonSet(
			t,
			"node.additionalArgs={--luks-open-flags=--perf-no_read_workqueue,--luks-open-flags=--perf-no_write_workqueue}",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		assert.Equal(t, []string{
			"node",
			"--name=bsu.csi.outscale.com",
			"--endpoint=$(CSI_ENDPOINT)",
			"--v=3",
			"--luks-open-flags=--perf-no_read_workqueue",
			"--luks-open-flags=--perf-no_write_workqueue",
			"--http-endpoint=:8084",
		},
			dep.Spec.Template.Spec.Containers[0].Args)
	})

	t.Run("updateStrategy can be set", func(t *testing.T) {
		dep := getDaemonSet(
			t,
			"node.updateStrategy.type=OnDelete",
			"node.updateStrategy.rollingUpdate.maxSurge=2",
			"node.updateStrategy.rollingUpdate.maxUnavailable=20%",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		assert.Equal(t, appsv1.DaemonSetUpdateStrategy{
			Type: appsv1.OnDeleteDaemonSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDaemonSet{
				MaxSurge:       new(intstr.FromInt(2)),
				MaxUnavailable: new(intstr.FromString("20%")),
			},
		},
			dep.Spec.UpdateStrategy)
	})

	t.Run("tolerations can be set", func(t *testing.T) {
		dep := getDaemonSet(
			t,
			"node.tolerateAllTaints=false",
			"node.tolerations[0].key=foo",
			"node.tolerations[0].operator=Exists",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		assert.Equal(t, []corev1.Toleration{
			{Key: "foo", Operator: corev1.TolerationOpExists},
		},
			dep.Spec.Template.Spec.Tolerations)
	})

	t.Run("imagePullSecrets can be set", func(t *testing.T) {
		dep := getDaemonSet(
			t,
			"imagePullSecrets[0].name=regcred",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		assert.Equal(t, []corev1.LocalObjectReference{
			{Name: "regcred"},
		},
			dep.Spec.Template.Spec.ImagePullSecrets)
	})
	t.Run("metrics can be disabled", func(t *testing.T) {
		dep := getDaemonSet(
			t,
			"node.metrics=false",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		assert.NotContains(t, dep.Spec.Template.Spec.Containers[0].Args, "--http-endpoint=:8084")
	})
	t.Run("metrics port can be configured", func(t *testing.T) {
		dep := getDaemonSet(
			t,
			"node.metricsPort=8085",
		)
		require.Len(t, dep.Spec.Template.Spec.Containers, 3)
		assert.Contains(t, dep.Spec.Template.Spec.Containers[0].Args, "--http-endpoint=:8085")
	})
}
