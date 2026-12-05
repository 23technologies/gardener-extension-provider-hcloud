/*
Copyright (c) 2021 SAP SE or an SAP affiliate company. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package controlplane contains functions used to provide /controlplane
package controlplane

import (
	"context"
	"fmt"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/coreos/go-systemd/v22/unit"
	extensionswebhook "github.com/gardener/gardener/extensions/pkg/webhook"
	gcontext "github.com/gardener/gardener/extensions/pkg/webhook/context"
	"github.com/gardener/gardener/extensions/pkg/webhook/controlplane"
	"github.com/gardener/gardener/extensions/pkg/webhook/controlplane/genericmutator"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	"github.com/gardener/gardener/pkg/component/nodemanagement/machinecontrollermanager"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	vpaautoscalingv1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	kubeletconfigv1beta1 "k8s.io/kubelet/config/v1beta1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/opendefensecloud/gardener-extension-provider-hcloud/pkg/hcloud"
	controllerapis "github.com/opendefensecloud/gardener-extension-provider-hcloud/pkg/hcloud/apis/controller"
	"github.com/opendefensecloud/gardener-extension-provider-hcloud/pkg/hcloud/apis/transcoder"
)

// NewEnsurer creates a new controlplane ensurer.
func NewEnsurer(mgr manager.Manager, logger logr.Logger) genericmutator.Ensurer {
	return &ensurer{
		client: mgr.GetClient(),
		logger: logger.WithName("hcloud-controlplane-ensurer"),
	}
}

type ensurer struct {
	genericmutator.NoopEnsurer
	client client.Client
	logger logr.Logger
}

// ImageVector is exposed for testing.
var ImageVector = controllerapis.ImageVector()

// InjectClient injects the given client into the ensurer.
func (e *ensurer) InjectClient(client client.Client) error {
	e.client = client
	return nil
}

// EnsureMachineControllerManagerDeployment ensures that the machine-controller-manager deployment conforms to the provider requirements.
func (e *ensurer) EnsureMachineControllerManagerDeployment(ctx context.Context, gctx gcontext.GardenContext, newObj, _ *appsv1.Deployment) error {
	image, err := ImageVector.FindImage(hcloud.MCMProviderHcloudImageName)
	if err != nil {
		return err
	}

	cluster, err := gctx.GetCluster(ctx)
	if err != nil {
		return err
	}

	newObj.Spec.Template.Spec.Containers = extensionswebhook.EnsureContainerWithName(
		newObj.Spec.Template.Spec.Containers,
		machinecontrollermanager.ProviderSidecarContainer(cluster.Shoot, newObj.Namespace, hcloud.Name, image.String()),
	)
	return nil
}

// EnsureMachineControllerManagerVPA ensures that the machine-controller-manager VPA conforms to the provider requirements.
func (e *ensurer) EnsureMachineControllerManagerVPA(_ context.Context, _ gcontext.GardenContext, newObj, _ *vpaautoscalingv1.VerticalPodAutoscaler) error {
	if newObj.Spec.ResourcePolicy == nil {
		newObj.Spec.ResourcePolicy = &vpaautoscalingv1.PodResourcePolicy{}
	}

	newObj.Spec.ResourcePolicy.ContainerPolicies = extensionswebhook.EnsureVPAContainerResourcePolicyWithName(
		newObj.Spec.ResourcePolicy.ContainerPolicies,
		machinecontrollermanager.ProviderSidecarVPAContainerPolicy(hcloud.Name),
	)
	return nil
}

// EnsureKubeAPIServerDeployment ensures that the kube-apiserver deployment conforms to the provider requirements.
func (e *ensurer) EnsureKubeAPIServerDeployment(ctx context.Context, gctx gcontext.GardenContext, new, old *appsv1.Deployment) error {
	template := &new.Spec.Template
	ps := &template.Spec
	cluster, err := gctx.GetCluster(ctx)
	if err != nil {
		return err
	}
	k8sVersion, err := semver.NewVersion(cluster.Shoot.Spec.Kubernetes.Version)
	if err != nil {
		return err
	}
	if c := extensionswebhook.ContainerWithName(ps.Containers, "kube-apiserver"); c != nil {
		ensureKubeAPIServerCommandLineArgs(c, k8sVersion)
	}
	return nil
}

// EnsureKubeControllerManagerDeployment ensures that the kube-controller-manager deployment conforms to the provider requirements.
func (e *ensurer) EnsureKubeControllerManagerDeployment(ctx context.Context, gctx gcontext.GardenContext, new, old *appsv1.Deployment) error {
	ensureKubeControllerManagerAnnotations(&new.Spec.Template)
	return nil
}

func ensureKubeAPIServerCommandLineArgs(c *corev1.Container, _ *semver.Version) {
	// The PersistentVolumeLabel admission plugin handling only applied to
	// Kubernetes < 1.31, which gardener >= v1.144 no longer supports.

	// Ensure CSI-related feature gates
	c.Command = extensionswebhook.EnsureNoStringWithPrefixContains(c.Command, "--feature-gates=",
		"CSINodeInfo=false", ",")
	c.Command = extensionswebhook.EnsureNoStringWithPrefixContains(c.Command, "--feature-gates=",
		"CSIDriverRegistry=false", ",")
}

func ensureKubeControllerManagerAnnotations(t *corev1.PodTemplateSpec) {
	// make sure to always remove this label
	delete(t.Labels, v1beta1constants.LabelNetworkPolicyToBlockedCIDRs)

	t.Labels = extensionswebhook.EnsureAnnotationOrLabel(t.Labels, v1beta1constants.LabelNetworkPolicyToPublicNetworks, v1beta1constants.LabelNetworkPolicyAllowed)
	t.Labels = extensionswebhook.EnsureAnnotationOrLabel(t.Labels, v1beta1constants.LabelNetworkPolicyToPrivateNetworks, v1beta1constants.LabelNetworkPolicyAllowed)
}

func (e *ensurer) ensureChecksumAnnotations(ctx context.Context, template *corev1.PodTemplateSpec, namespace string) error {
	return controlplane.EnsureConfigMapChecksumAnnotation(ctx, template, e.client, namespace, hcloud.CloudProviderConfig)
}

// EnsureKubeletServiceUnitOptions ensures that the kubelet.service unit options conform to the provider requirements.
func (e *ensurer) EnsureKubeletServiceUnitOptions(ctx context.Context, gctx gcontext.GardenContext, kubeletVersion *semver.Version, new, old []*unit.UnitOption) ([]*unit.UnitOption, error) {
	if opt := extensionswebhook.UnitOptionWithSectionAndName(new, "Service", "ExecStart"); opt != nil {
		command := extensionswebhook.DeserializeCommandLine(opt.Value)
		command = ensureKubeletCommandLineArgs(command, kubeletVersion)
		opt.Value = extensionswebhook.SerializeCommandLine(command, 1, " \\\n    ")
	}

	new = extensionswebhook.EnsureUnitOption(new, &unit.UnitOption{
		Section: "Service",
		Name:    "ExecStartPre",
		Value:   `/bin/sh -c 'hostnamectl set-hostname $(cat /etc/hostname | cut -d '.' -f 1)'`,
	})
	return new, nil
}

func ensureKubeletCommandLineArgs(command []string, kubeletVersion *semver.Version) []string {
	// As of now, it seems that the --cloud-provider=external flag will stay for a while.
	// See also https://github.com/hetznercloud/hcloud-cloud-controller-manager/issues/298

	firstUnsupportedVersion := semver.MustParse("v1.99")

	if kubeletVersion.LessThan(firstUnsupportedVersion) {
		command = extensionswebhook.EnsureStringWithPrefix(command, "--cloud-provider=", "external")
	}

	return command
}

// EnsureKubeletConfiguration ensures that the kubelet configuration conforms to the provider requirements.
func (e *ensurer) EnsureKubeletConfiguration(ctx context.Context, gctx gcontext.GardenContext, kubeletVersion *semver.Version, new, old *kubeletconfigv1beta1.KubeletConfiguration) error {
	// Make sure CSI-related feature gates are not enabled
	// TODO Leaving these enabled shouldn't do any harm, perhaps remove this code when properly tested?
	delete(new.FeatureGates, "VolumeSnapshotDataSource")
	delete(new.FeatureGates, "CSINodeInfo")
	delete(new.FeatureGates, "CSIDriverRegistry")

	firstUnsupportedVersion := semver.MustParse("v1.23")

	if kubeletVersion.LessThan(firstUnsupportedVersion) {
		new.EnableControllerAttachDetach = ptr.To(true)
	}

	return nil
}

// ShouldProvisionKubeletCloudProviderConfig returns true if the cloud provider config file should be added to the kubelet configuration.
func (e *ensurer) ShouldProvisionKubeletCloudProviderConfig(context.Context, gcontext.GardenContext, *semver.Version) bool {
	return true
}

// EnsureKubeletCloudProviderConfig ensures that the cloud provider config file conforms to the provider requirements.
func (e *ensurer) EnsureKubeletCloudProviderConfig(ctx context.Context, gctx gcontext.GardenContext, kubeletVersion *semver.Version, data *string, namespace string) error {
	// Get `cloud-provider-config` ConfigMap
	var cm corev1.ConfigMap
	err := e.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: hcloud.CloudProviderConfig}, &cm)
	if err != nil {
		if errors.IsNotFound(err) {
			e.logger.Info("configmap not found", "name", hcloud.CloudProviderConfig, "namespace", namespace)
			return nil
		}
		return fmt.Errorf("could not get configmap '%s/%s': %w", namespace, hcloud.CloudProviderConfig, err)
	}

	// Check if the data has "cloudprovider.conf" key
	if cm.Data == nil || cm.Data[hcloud.CloudProviderConfigMapKey] == "" {
		return nil
	}

	// Overwrite data variable
	*data = cm.Data[hcloud.CloudProviderConfigMapKey]
	return nil
}

// EnsureAdditionalFile ensures additional systemd files
// "old" might be "nil" and must always be checked.
func (e *ensurer) EnsureAdditionalFiles(ctx context.Context, gctx gcontext.GardenContext, new, old *[]extensionsv1alpha1.File) error {
	cloudProfileConfig, err := transcoder.DecodeCloudProfileConfigFromGardenContext(ctx, gctx)
	if err != nil {
		return err
	}

	if cloudProfileConfig.DockerDaemonOptions != nil && cloudProfileConfig.DockerDaemonOptions.HTTPProxyConf != nil {
		addDockerHTTPProxyFile(new, *cloudProfileConfig.DockerDaemonOptions.HTTPProxyConf)
	}

	if cloudProfileConfig.DockerDaemonOptions != nil && len(cloudProfileConfig.DockerDaemonOptions.InsecureRegistries) != 0 {
		addMergeDockerJSONFile(new, cloudProfileConfig.DockerDaemonOptions.InsecureRegistries)
	}

	return nil
}

// EnsureAdditionalProvisionFiles ensures additional files for the 'provision' OperatingSystemConfig.
// "old" might be "nil" and must always be checked.
func (e *ensurer) EnsureAdditionalProvisionFiles(ctx context.Context, gctx gcontext.GardenContext, new, old *[]extensionsv1alpha1.File) error {
	addContainerdAptPinFile(new)
	return nil
}

// addContainerdAptPinFile writes an APT preferences file that refuses the broken
// containerd versions 2.2.0 and 2.2.1 (Pin-Priority < 0 => never installed).
// Ubuntu ships 2.2.1 in the jammy/noble -updates pockets, whose 'ctr images mount'
// is broken (containerd/containerd#12549, fixed in 2.2.2 via containerd/containerd#12831);
// gardener-node-init depends on it, so worker nodes never join.
//
// The pin is version-conditioned rather than release-forcing on purpose: it must
// protect 22.04/24.04 (which fall back to their 1.7.x release pocket) without
// constraining 26.04+, which ships the fixed 2.2.2 and has no 1.7.x at all. It runs
// unconditionally because EnsureAdditionalProvisionFiles does not receive the OSC
// and cannot determine the pool's Ubuntu version; refusing only the broken versions
// achieves the OS-gated effect. The OS extension's provision script writes OSC files
// before its 'apt-get install containerd' line, so the pin takes effect on first
// install; on operating systems without APT the file is inert.
// See gardener/gardener-extension-os-ubuntu#313.
func addContainerdAptPinFile(new *[]extensionsv1alpha1.File) {
	var (
		permissions int32 = 0644
		content           = `Explanation: Ubuntu ships containerd 2.2.0/2.2.1 in the jammy/noble -updates
Explanation: pockets; their 'ctr images mount' is broken (containerd/containerd#12549),
Explanation: which gardener-node-init requires, so worker nodes never join. Fixed in
Explanation: 2.2.2 (containerd/containerd#12831). Refuse only the broken versions so
Explanation: 22.04/24.04 fall back to their 1.7.x release pocket and 26.04+ use 2.2.2+.
Explanation: See gardener/gardener-extension-os-ubuntu#313.
Package: containerd
Pin: version 2.2.0-*
Pin-Priority: -1

Package: containerd
Pin: version 2.2.1-*
Pin-Priority: -1
`
	)

	appendUniqueFile(new, extensionsv1alpha1.File{
		Path:        "/etc/apt/preferences.d/gardener-containerd-pin",
		Permissions: &permissions,
		Content: extensionsv1alpha1.FileContent{
			Inline: &extensionsv1alpha1.FileContentInline{
				Encoding: "",
				Data:     content,
			},
		},
	})
}

func addDockerHTTPProxyFile(new *[]extensionsv1alpha1.File, httpProxyConf string) {
	var (
		permissions int32 = 0644
	)

	appendUniqueFile(new, extensionsv1alpha1.File{
		Path:        "/etc/systemd/system/docker.service.d/http-proxy.conf",
		Permissions: &permissions,
		Content: extensionsv1alpha1.FileContent{
			Inline: &extensionsv1alpha1.FileContentInline{
				Encoding: "",
				Data:     httpProxyConf,
			},
		},
	})
}

func addMergeDockerJSONFile(new *[]extensionsv1alpha1.File, insecureRegistries []string) {
	var (
		permissions int32 = 0755
		template          = `#!/bin/sh
DOCKER_CONF=/etc/docker/daemon.json

if [ ! -f ${DOCKER_CONF} ]; then
  echo "{}" > ${DOCKER_CONF}
fi
if [ ! -f ${DOCKER_CONF}.org ]; then
  mv ${DOCKER_CONF} ${DOCKER_CONF}.org
fi
echo '{"insecure-registries":["@@"]}' | jq -s '.[0] * .[1]' ${DOCKER_CONF}.org - > ${DOCKER_CONF}
`
	)

	content := strings.ReplaceAll(template, "@@", strings.Join(insecureRegistries, `","`))
	appendUniqueFile(new, extensionsv1alpha1.File{
		Path:        "/opt/bin/merge-docker-json.sh",
		Permissions: &permissions,
		Content: extensionsv1alpha1.FileContent{
			Inline: &extensionsv1alpha1.FileContentInline{
				Encoding: "",
				Data:     content,
			},
		},
	})
}

// EnsureAdditionalUnits ensures that additional required system units are added.
func (e *ensurer) EnsureAdditionalUnits(ctx context.Context, gctx gcontext.GardenContext, new, _ *[]extensionsv1alpha1.Unit) error {
	var (
		command           = extensionsv1alpha1.CommandStart
		trueVar           = true
		customUnitContent = `[Unit]
Description=Extend dockerd configuration file
Before=dockerd.service
[Install]
WantedBy=dockerd.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/opt/bin/merge-docker-json.sh
`
	)

	cloudProfileConfig, err := transcoder.DecodeCloudProfileConfigFromGardenContext(ctx, gctx)
	if err != nil {
		return err
	}

	if cloudProfileConfig.DockerDaemonOptions != nil && len(cloudProfileConfig.DockerDaemonOptions.InsecureRegistries) != 0 {
		extensionswebhook.AppendUniqueUnit(new, extensionsv1alpha1.Unit{
			Name:    "merge-docker-json.service",
			Enable:  &trueVar,
			Command: &command,
			Content: &customUnitContent,
		})
	}
	return nil
}

// appendUniqueFile appends a unit file only if it does not exist, otherwise overwrite content of previous files
func appendUniqueFile(files *[]extensionsv1alpha1.File, file extensionsv1alpha1.File) {
	resFiles := make([]extensionsv1alpha1.File, 0, len(*files))

	for _, f := range *files {
		if f.Path != file.Path {
			resFiles = append(resFiles, f)
		}
	}

	*files = append(resFiles, file)
}
