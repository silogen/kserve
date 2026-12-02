/*
Copyright 2026 The KServe Authors.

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

package llmisvc_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha1"
	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"github.com/kserve/kserve/pkg/controller/v1alpha2/llmisvc"
	kservetesting "github.com/kserve/kserve/pkg/testing"
)

func readSGLangDiffusionPreset(t *testing.T, dir, file string, into any) {
	t.Helper()
	path := filepath.Join(kservetesting.ProjectRoot(), "config", dir, file)
	data, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err, "missing SGLang Diffusion manifest %s", file)
	require.NoError(t, yaml.Unmarshal(data, into))
}

// The SGLang Diffusion template must stay a thin overlay on the SGLang LLM
// template: it swaps the launch command, working directory and startup probe,
// while ports, env, security context, volumes and the remaining probes are
// inherited. The image is supplied by the ServingRuntime, like the base
// template's.
func TestSGLangDiffusionTemplateIsOverlayOnly(t *testing.T) {
	overlay := &v1alpha2.LLMInferenceServiceConfig{}
	readSGLangDiffusionPreset(t, "llmisvcconfig", "config-sglang-diffusion-template.yaml", overlay)

	require.Equal(t, "kserve-config-sglang-diffusion-template", overlay.Name)
	require.NotNil(t, overlay.Spec.Template)
	require.Len(t, overlay.Spec.Template.Containers, 1)

	main := overlay.Spec.Template.Containers[0]
	require.Equal(t, "main", main.Name)
	require.Empty(t, main.Image, "the image comes from the kserve-llm-sglang-diffusion ServingRuntime")
	require.Empty(t, main.Args, "container args are reserved for the service")
	require.Empty(t, main.Env, "container env is inherited from the SGLang template")
	require.Empty(t, main.Ports, "ports are inherited from the SGLang template")
	require.Empty(t, main.VolumeMounts, "volume mounts are inherited from the SGLang template")
	require.Nil(t, main.SecurityContext, "the security context is inherited from the SGLang template")
	require.Nil(t, main.LivenessProbe, "the liveness probe is inherited from the SGLang template")
	require.Nil(t, main.ReadinessProbe, "the readiness probe is inherited from the SGLang template")
	require.Empty(t, overlay.Spec.Template.Volumes, "volumes are inherited from the SGLang template")
	require.NotNil(t, main.StartupProbe, "diffusion weights need a longer startup budget")
}

// The well-known runtime ships the image the overlay leaves out, under the
// name the controller keys the diffusion path on.
func TestSGLangDiffusionRuntimeManifest(t *testing.T) {
	runtime := &v1alpha1.ClusterServingRuntime{}
	readSGLangDiffusionPreset(t, "runtimes", "kserve-llm-sglang-diffusion.yaml", runtime)

	require.Equal(t, llmisvc.SGLangDiffusionServingRuntimeName, runtime.Name)
	require.Len(t, runtime.Spec.Containers, 1)
	require.Equal(t, "main", runtime.Spec.Containers[0].Name)
	require.NotEmpty(t, runtime.Spec.Containers[0].Image)
	require.Len(t, runtime.Spec.SupportedModelFormats, 1)
	require.False(t, ptr.Deref(runtime.Spec.SupportedModelFormats[0].AutoSelect, false),
		"the runtime must only be selected explicitly through spec.runtime")
}

// Rendering the layers the controller selects for the diffusion runtime
// (runtime image < SGLang template < diffusion overlay < service) must launch
// the diffusion server, not the LLM one, and keep everything the overlay does
// not own.
func TestSGLangDiffusionTemplateRendersOnSGLangTemplate(t *testing.T) {
	base := &v1alpha2.LLMInferenceServiceConfig{}
	readSGLangDiffusionPreset(t, "llmisvcconfig", "config-sglang-template.yaml", base)
	overlay := &v1alpha2.LLMInferenceServiceConfig{}
	readSGLangDiffusionPreset(t, "llmisvcconfig", "config-sglang-diffusion-template.yaml", overlay)
	runtime := &v1alpha1.ClusterServingRuntime{}
	readSGLangDiffusionPreset(t, "runtimes", "kserve-llm-sglang-diffusion.yaml", runtime)

	llmSvc := llmisvc.LLMInferenceServiceSample()
	llmSvc.Spec.Runtime = ptr.To(llmisvc.SGLangDiffusionServingRuntimeName)
	llmSvc.Spec.Template = &corev1.PodSpec{
		Containers: []corev1.Container{{
			Name: "main",
			Args: []string{"--num-gpus", "2"},
		}},
	}

	runtimeSpec := v1alpha2.LLMInferenceServiceSpec{
		WorkloadSpec: v1alpha2.WorkloadSpec{
			Template: &corev1.PodSpec{Containers: runtime.Spec.Containers},
		},
	}
	merged, err := llmisvc.MergeSpecs(t.Context(), runtimeSpec, base.Spec, overlay.Spec, llmSvc.Spec)
	require.NoError(t, err)

	effectiveSvc := llmSvc.DeepCopy()
	effectiveSvc.Spec = merged
	out, err := llmisvc.ReplaceVariables(effectiveSvc, &v1alpha2.LLMInferenceServiceConfig{Spec: merged}, &llmisvc.Config{})
	require.NoError(t, err)

	main := findMainContainerForPresetTest(t, out.Spec.Template.Containers)

	// Owned by the overlay.
	require.Len(t, main.Command, 4)
	script := main.Command[2]
	require.Contains(t, script, "sglang serve\n")
	require.Contains(t, script, "--model-type diffusion\n")
	require.Contains(t, script, "--model-path /mnt/models\n")
	require.Contains(t, script, `--served-model-name "`+*llmSvc.Spec.Model.Name+`"`)
	require.Contains(t, script, "--port 8000\n")
	require.NotContains(t, script, "sglang.launch_server", "the LLM launch command must be replaced, not appended to")
	require.NotContains(t, script, "--tp", "spec.parallelism is not mapped for diffusion")
	require.False(t, strings.Contains(script, "{{"), "command must be fully rendered:\n%s", script)
	require.Equal(t, "--", main.Command[3])
	require.Equal(t, "/home", main.WorkingDir)
	require.Equal(t, int32(120), main.StartupProbe.FailureThreshold)
	require.Equal(t, int32(30), main.StartupProbe.PeriodSeconds)
	require.Equal(t, "/health", main.StartupProbe.HTTPGet.Path)

	// From the service.
	require.Equal(t, []string{"--num-gpus", "2"}, main.Args)

	// From the runtime.
	require.Equal(t, runtime.Spec.Containers[0].Image, main.Image)

	// Inherited from the SGLang template.
	baseMain := findMainContainerForPresetTest(t, base.Spec.Template.Containers)
	require.Equal(t, baseMain.Ports, main.Ports)
	require.Equal(t, baseMain.Env, main.Env)
	require.Equal(t, baseMain.SecurityContext, main.SecurityContext)
	require.Equal(t, baseMain.LivenessProbe, main.LivenessProbe)
	require.Equal(t, baseMain.ReadinessProbe, main.ReadinessProbe)
	require.Equal(t, baseMain.VolumeMounts, main.VolumeMounts)
	require.Equal(t, base.Spec.Template.Volumes, out.Spec.Template.Volumes)

	// The working directory must be one of the writable mounts: the root
	// filesystem is read-only and the server saves media relative to it.
	require.True(t, ptr.Deref(main.SecurityContext.ReadOnlyRootFilesystem, false))
	var mounted bool
	for _, m := range main.VolumeMounts {
		if m.MountPath == main.WorkingDir && !m.ReadOnly {
			mounted = true
		}
	}
	require.True(t, mounted, "workingDir %q must be a writable volume mount", main.WorkingDir)
}

// isSGLangDiffusionRuntime gates the diffusion overlay; isModalityRuntime gates
// what the diffusion and omni runtimes share: the modality route rules and the
// load-only EPP preset.
func TestIsSGLangDiffusionRuntime(t *testing.T) {
	require.False(t, llmisvc.IsSGLangDiffusionRuntimeForTest(nil))
	require.False(t, llmisvc.IsSGLangDiffusionRuntimeForTest(ptr.To("")))
	require.False(t, llmisvc.IsSGLangDiffusionRuntimeForTest(ptr.To(llmisvc.SGLangServingRuntimeName)))
	require.False(t, llmisvc.IsSGLangDiffusionRuntimeForTest(ptr.To(llmisvc.OmniServingRuntimeName)))
	require.True(t, llmisvc.IsSGLangDiffusionRuntimeForTest(ptr.To("kserve-llm-sglang-diffusion")))

	require.False(t, llmisvc.IsModalityRuntimeForTest(nil))
	require.False(t, llmisvc.IsModalityRuntimeForTest(ptr.To("")))
	require.False(t, llmisvc.IsModalityRuntimeForTest(ptr.To(llmisvc.SGLangServingRuntimeName)))
	require.True(t, llmisvc.IsModalityRuntimeForTest(ptr.To(llmisvc.OmniServingRuntimeName)))
	require.True(t, llmisvc.IsModalityRuntimeForTest(ptr.To(llmisvc.SGLangDiffusionServingRuntimeName)))
}

// SGLang Diffusion services are not omni services: --omni is a vLLM-Omni flag
// and must not reach `sglang serve`.
func TestSGLangDiffusionGetsNoOmniArg(t *testing.T) {
	require.False(t, llmisvc.IsOmniRuntimeForTest(ptr.To(llmisvc.SGLangDiffusionServingRuntimeName)))
}
