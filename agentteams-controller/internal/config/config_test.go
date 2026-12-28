package config

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// Provide AS tokens for all tests so LoadConfig() does not panic.
	os.Setenv("AGENTTEAMS_MATRIX_APPSERVICE_AS_TOKEN", "test-as-token")
	os.Setenv("AGENTTEAMS_MATRIX_APPSERVICE_HS_TOKEN", "test-hs-token")
	os.Exit(m.Run())
}

func TestNormalizeMinIOS3Endpoint(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"", ""},
		{"http://fs-local.agentteams.io:9000", "http://fs-local.agentteams.io:9000"},
		{"http://fs-local.agentteams.io:8080", "http://fs-local.agentteams.io:9000"},
		{"http://agentteams-controller:8080", "http://agentteams-controller:9000"},
		{"http://example:18080", "http://example:18080"},
	}
	for _, tc := range tests {
		if got := normalizeMinIOS3Endpoint(tc.in); got != tc.want {
			t.Errorf("normalizeMinIOS3Endpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLoadConfigMetricsBindAddrDefaultsByMode(t *testing.T) {
	t.Run("embedded", func(t *testing.T) {
		t.Setenv("AGENTTEAMS_KUBE_MODE", "embedded")
		t.Setenv("AGENTTEAMS_METRICS_BIND_ADDR", "")
		cfg := LoadConfig()
		if cfg.MetricsBindAddr != "0" {
			t.Fatalf("MetricsBindAddr = %q, want disabled metrics in embedded mode", cfg.MetricsBindAddr)
		}
	})

	t.Run("incluster", func(t *testing.T) {
		t.Setenv("AGENTTEAMS_KUBE_MODE", "incluster")
		t.Setenv("AGENTTEAMS_METRICS_BIND_ADDR", "")
		cfg := LoadConfig()
		if cfg.MetricsBindAddr != ":8080" {
			t.Fatalf("MetricsBindAddr = %q, want :8080 in incluster mode", cfg.MetricsBindAddr)
		}
	})
}

func TestLoadConfigMetricsBindAddrPrefersAgentTeamsEnv(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "incluster")
	t.Setenv("AGENTTEAMS_METRICS_BIND_ADDR", ":19090")

	cfg := LoadConfig()
	if cfg.MetricsBindAddr != ":19090" {
		t.Fatalf("MetricsBindAddr = %q, want AGENTTEAMS_METRICS_BIND_ADDR", cfg.MetricsBindAddr)
	}
}

func TestLoadConfigEmbeddedPreservesWorkerAIGatewayURL(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "embedded")
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", "http://agentteams-controller:8090")
	t.Setenv("AGENTTEAMS_MATRIX_URL", "http://127.0.0.1:6167")
	t.Setenv("AGENTTEAMS_FS_ENDPOINT", "http://127.0.0.1:9000")
	t.Setenv("AGENTTEAMS_AI_GATEWAY_URL", "http://aigw-local.agentteams.io:8080")

	cfg := LoadConfig()

	if got, want := cfg.WorkerEnv.MatrixURL, "http://agentteams-controller:6167"; got != want {
		t.Fatalf("WorkerEnv.MatrixURL = %q, want %q", got, want)
	}
	if got, want := cfg.WorkerEnv.FSEndpoint, "http://agentteams-controller:9000"; got != want {
		t.Fatalf("WorkerEnv.FSEndpoint = %q, want %q", got, want)
	}
	if got, want := cfg.WorkerEnv.AIGatewayURL, "http://aigw-local.agentteams.io:8080"; got != want {
		t.Fatalf("WorkerEnv.AIGatewayURL = %q, want %q", got, want)
	}
	if got, want := cfg.GatewayConfig().DataPlaneURL, "http://aigw-local.agentteams.io:8080"; got != want {
		t.Fatalf("GatewayConfig().DataPlaneURL = %q, want %q", got, want)
	}
}

// TestLoadConfigEmbeddedExternalS3WorkerStorageWiring feeds the exact env
// values the embedded installer emits for an external-S3 controller (custom
// bucket) and asserts the full wiring: child runtimes keep the external
// endpoint, Matrix still routes through the controller, and every storage
// path (mc prefix, admin-client bucket, worker env) addresses the same
// bucket.
func TestLoadConfigEmbeddedExternalS3WorkerStorageWiring(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "embedded")
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", "http://agentteams-controller:8090")
	t.Setenv("AGENTTEAMS_MATRIX_URL", "http://127.0.0.1:6167")
	t.Setenv("AGENTTEAMS_STORAGE_PROVIDER", "s3")
	const endpoint = "http://s3.external.test:8080"
	t.Setenv("AGENTTEAMS_FS_ENDPOINT", endpoint)
	t.Setenv("AGENTTEAMS_FS_BUCKET", "review-external-bucket")
	t.Setenv("AGENTTEAMS_FS_ACCESS_KEY", "test-access-key")
	t.Setenv("AGENTTEAMS_FS_SECRET_KEY", "test-secret-key")

	cfg := LoadConfig()

	// The external S3 endpoint must survive for child runtimes; rewriting
	// it to the controller host sends workers to the embedded MinIO sidecar.
	if got := cfg.WorkerEnv.FSEndpoint; got != endpoint {
		t.Fatalf("WorkerEnv.FSEndpoint = %q, want the external S3 endpoint preserved", got)
	}
	if got := cfg.ManagerAgentEnv()["AGENTTEAMS_FS_ENDPOINT"]; got != endpoint {
		t.Fatalf("Manager endpoint = %q, want %q", got, endpoint)
	}
	// Matrix (Tuwunel) still runs in the controller container and keeps the
	// controller-host rewrite.
	if got := cfg.WorkerEnv.MatrixURL; got != "http://agentteams-controller:6167" {
		t.Fatalf("WorkerEnv.MatrixURL = %q, want http://agentteams-controller:6167", got)
	}
	// One bucket for the admin client, the mc CLI path and the minio-go
	// SDK write: the prefix's bucket segment must track FS_BUCKET.
	if got := cfg.WorkerEnv.FSBucket; got != "review-external-bucket" {
		t.Fatalf("WorkerEnv.FSBucket = %q, want review-external-bucket", got)
	}
	if got := cfg.WorkerEnv.StoragePrefix; got != "agentteams/review-external-bucket" {
		t.Fatalf("WorkerEnv.StoragePrefix = %q, want agentteams/review-external-bucket", got)
	}
	ossCfg := cfg.OSSConfig()
	if got := ossCfg.Bucket; got != "review-external-bucket" {
		t.Fatalf("OSSConfig().Bucket = %q, want review-external-bucket", got)
	}
	if got := ossCfg.StoragePrefix; got != "agentteams/review-external-bucket" {
		t.Fatalf("OSSConfig().StoragePrefix = %q, want agentteams/review-external-bucket", got)
	}
	if got := ossCfg.Endpoint; got != endpoint {
		t.Fatalf("OSSConfig().Endpoint = %q, want the external S3 endpoint", got)
	}
}

// TestLoadConfigEmbeddedMinIOStillRewritesEndpoint is the control case:
// with the embedded MinIO provider the controller-host rewrite must stay,
// because the sidecar is only reachable through the controller container
// on the Docker network.
func TestLoadConfigEmbeddedMinIOStillRewritesEndpoint(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "embedded")
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", "http://agentteams-controller:8090")
	t.Setenv("AGENTTEAMS_STORAGE_PROVIDER", "minio")
	t.Setenv("AGENTTEAMS_FS_ENDPOINT", "http://127.0.0.1:8080")

	cfg := LoadConfig()

	if got := cfg.WorkerEnv.FSEndpoint; got != "http://agentteams-controller:9000" {
		t.Fatalf("WorkerEnv.FSEndpoint = %q, want the embedded-MinIO rewrite retained", got)
	}
	if got, want := cfg.OSSConfig().Endpoint, "http://127.0.0.1:9000"; got != want {
		t.Fatalf("OSSConfig().Endpoint = %q, want %q", got, want)
	}
}

// TestLoadConfigStoragePrefixDefaultsTrackBucket covers the controller
// side (no embedded rewrite involved): without an explicit
// AGENTTEAMS_STORAGE_PREFIX the default is derived from the configured
// bucket, and the default bucket keeps the historical prefix value.
func TestLoadConfigStoragePrefixDefaultsTrackBucket(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "incluster")
	t.Setenv("AGENTTEAMS_FS_BUCKET", "custom-bucket")

	cfg := LoadConfig()

	if got := cfg.OSSStoragePrefix; got != "agentteams/custom-bucket" {
		t.Fatalf("OSSStoragePrefix = %q, want agentteams/custom-bucket", got)
	}
	if got := cfg.WorkerEnv.StoragePrefix; got != "agentteams/custom-bucket" {
		t.Fatalf("WorkerEnv.StoragePrefix = %q, want agentteams/custom-bucket", got)
	}

	// Control: no FS_BUCKET override -> the historical default prefix.
	t.Setenv("AGENTTEAMS_FS_BUCKET", "")
	cfg = LoadConfig()
	if got := cfg.OSSStoragePrefix; got != "agentteams/agentteams-storage" {
		t.Fatalf("OSSStoragePrefix (default bucket) = %q, want agentteams/agentteams-storage", got)
	}
}

func TestLoadConfigAppliesManagerSpec(t *testing.T) {
	t.Setenv("AGENTTEAMS_MANAGER_SPEC", `{
		"model":"qwen-max",
		"runtime":"copaw",
		"image":"agentteams/manager:test",
		"resources":{
			"requests":{"cpu":"750m","memory":"1536Mi"},
			"limits":{"cpu":"3","memory":"5Gi"}
		}
	}`)
	t.Setenv("AGENTTEAMS_DEFAULT_MODEL", "qwen-default")
	t.Setenv("AGENTTEAMS_MATRIX_APPSERVICE_AS_TOKEN", "test-as-token-for-unit-tests")
	t.Setenv("AGENTTEAMS_MATRIX_APPSERVICE_HS_TOKEN", "test-hs-token-for-unit-tests")

	cfg := LoadConfig()

	if cfg.ManagerModel != "qwen-max" {
		t.Fatalf("ManagerModel = %q, want %q", cfg.ManagerModel, "qwen-max")
	}
	if cfg.ManagerRuntime != "copaw" {
		t.Fatalf("ManagerRuntime = %q, want %q", cfg.ManagerRuntime, "copaw")
	}
	if cfg.ManagerImage != "agentteams/manager:test" {
		t.Fatalf("ManagerImage = %q, want %q", cfg.ManagerImage, "agentteams/manager:test")
	}
	if cfg.K8sManagerCPURequest != "750m" {
		t.Fatalf("K8sManagerCPURequest = %q, want %q", cfg.K8sManagerCPURequest, "750m")
	}
	if cfg.K8sManagerMemoryRequest != "1536Mi" {
		t.Fatalf("K8sManagerMemoryRequest = %q, want %q", cfg.K8sManagerMemoryRequest, "1536Mi")
	}
	if cfg.K8sManagerCPU != "3" {
		t.Fatalf("K8sManagerCPU = %q, want %q", cfg.K8sManagerCPU, "3")
	}
	if cfg.K8sManagerMemory != "5Gi" {
		t.Fatalf("K8sManagerMemory = %q, want %q", cfg.K8sManagerMemory, "5Gi")
	}
	if cfg.ManagerSpecResources == nil {
		t.Fatal("ManagerSpecResources = nil, want resources from AGENTTEAMS_MANAGER_SPEC")
	}
	if cfg.ManagerSpecResources.Requests.CPU != "750m" || cfg.ManagerSpecResources.Limits.Memory != "5Gi" {
		t.Fatalf("ManagerSpecResources = %+v", cfg.ManagerSpecResources)
	}
}

func TestLoadConfigUsesManagerEnvFallback(t *testing.T) {
	t.Setenv("AGENTTEAMS_MANAGER_MODEL", "env-model")
	t.Setenv("AGENTTEAMS_MANAGER_RUNTIME", "openclaw")
	t.Setenv("AGENTTEAMS_MANAGER_IMAGE", "agentteams/manager:env")
	t.Setenv("AGENTTEAMS_K8S_MANAGER_CPU", "4")
	t.Setenv("AGENTTEAMS_K8S_MANAGER_MEMORY", "6Gi")

	cfg := LoadConfig()

	if cfg.ManagerModel != "env-model" {
		t.Fatalf("ManagerModel = %q, want %q", cfg.ManagerModel, "env-model")
	}
	if cfg.ManagerRuntime != "openclaw" {
		t.Fatalf("ManagerRuntime = %q, want %q", cfg.ManagerRuntime, "openclaw")
	}
	if cfg.ManagerImage != "agentteams/manager:env" {
		t.Fatalf("ManagerImage = %q, want %q", cfg.ManagerImage, "agentteams/manager:env")
	}
	if cfg.K8sManagerCPU != "4" {
		t.Fatalf("K8sManagerCPU = %q, want %q", cfg.K8sManagerCPU, "4")
	}
	if cfg.K8sManagerMemory != "6Gi" {
		t.Fatalf("K8sManagerMemory = %q, want %q", cfg.K8sManagerMemory, "6Gi")
	}
}

func TestBackendConfigsIncludeQwenPawWorkerImage(t *testing.T) {
	t.Setenv("AGENTTEAMS_QWENPAW_WORKER_IMAGE", "agentteams/agentteams-harness-qwenpaw:test")

	cfg := LoadConfig()

	for name, got := range map[string]string{
		"docker":  cfg.DockerConfig().QwenPawWorkerImage,
		"k8s":     cfg.K8sConfig().QwenPawWorkerImage,
		"sandbox": cfg.SandboxConfig().QwenPawWorkerImage,
	} {
		if want := "agentteams/agentteams-harness-qwenpaw:test"; got != want {
			t.Fatalf("%s QwenPawWorkerImage = %q, want %q", name, got, want)
		}
	}
}

func TestBackendConfigsResolveCodexWorkerImage(t *testing.T) {
	const repository = "higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-harness-codex"
	tests := []struct {
		name    string
		version string
		image   string
		want    string
	}{
		{name: "release", version: "v1.3.0", want: repository + ":v1.3.0"},
		{name: "preview", version: "v1.3.0-rc.1", want: repository + ":v1.3.0-rc.1"},
		{name: "development", version: "dev", want: repository + ":v1.2.9"},
		{name: "local build", version: "local-20261211", want: repository + ":v1.2.9"},
		{name: "explicit override", version: "v1.3.0", image: "example.test/codex:custom", want: "example.test/codex:custom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_CODEX_WORKER_IMAGE", tt.image)
			cfg := LoadConfig()
			cfg.Version = tt.version
			for name, got := range map[string]string{
				"docker":  cfg.DockerConfig().CodexWorkerImage,
				"k8s":     cfg.K8sConfig().CodexWorkerImage,
				"sandbox": cfg.SandboxConfig().CodexWorkerImage,
			} {
				if got != tt.want {
					t.Errorf("%s CodexWorkerImage = %q, want %q", name, got, tt.want)
				}
			}
		})
	}
}

func TestBackendConfigsResolveOpenCodeWorkerImage(t *testing.T) {
	for _, image := range []string{"", "example.test/opencode:custom"} {
		t.Run(image, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_OPENCODE_WORKER_IMAGE", image)
			cfg := LoadConfig()
			for name, got := range map[string]string{
				"docker":  cfg.DockerConfig().OpenCodeWorkerImage,
				"k8s":     cfg.K8sConfig().OpenCodeWorkerImage,
				"sandbox": cfg.SandboxConfig().OpenCodeWorkerImage,
			} {
				if got != image {
					t.Errorf("%s OpenCodeWorkerImage = %q, want %q", name, got, image)
				}
			}
		})
	}
}

func TestBackendConfigsIncludeDeepSeekHarnessWorkerImage(t *testing.T) {
	t.Setenv("AGENTTEAMS_DEEPSEEK_HARNESS_WORKER_IMAGE", "agentteams/agentteams-harness-deepseek:test")

	cfg := LoadConfig()

	for name, got := range map[string]string{
		"docker":  cfg.DockerConfig().DeepSeekHarnessWorkerImage,
		"k8s":     cfg.K8sConfig().DeepSeekHarnessWorkerImage,
		"sandbox": cfg.SandboxConfig().DeepSeekHarnessWorkerImage,
	} {
		if want := "agentteams/agentteams-harness-deepseek:test"; got != want {
			t.Fatalf("%s DeepSeekHarnessWorkerImage = %q, want %q", name, got, want)
		}
	}
}

func TestBackendConfigsDefaultToIndependentDeepSeekHarnessVersion(t *testing.T) {
	t.Setenv("AGENTTEAMS_DEEPSEEK_HARNESS_WORKER_IMAGE", "")

	cfg := LoadConfig()

	for name, got := range map[string]string{
		"docker":  cfg.DockerConfig().DeepSeekHarnessWorkerImage,
		"k8s":     cfg.K8sConfig().DeepSeekHarnessWorkerImage,
		"sandbox": cfg.SandboxConfig().DeepSeekHarnessWorkerImage,
	} {
		if want := "agentteams/agentteams-harness-deepseek:v0.1.2"; got != want {
			t.Fatalf("%s DeepSeekHarnessWorkerImage = %q, want %q", name, got, want)
		}
	}
}

// TestBackendConfigsKeepLegacyCopawWorkerImage pins the legacy upgrade
// contract (issue #1310): existing CoPaw workers commonly carry an empty
// spec.image and resolve their image from the deployment's
// AGENTTEAMS_COPAW_WORKER_IMAGE env (carried forward from the
// pre-upgrade env file by the installer, or pinned in Helm values). That
// deployment value must reach every backend instead of silently falling
// back to the built-in agentteams-copaw-worker:latest default, which
// would change (or break the pull of) the running image on the next
// wake/recreation after a controller upgrade.
func TestBackendConfigsKeepLegacyCopawWorkerImage(t *testing.T) {
	t.Setenv("AGENTTEAMS_COPAW_WORKER_IMAGE", "private.registry.example/agentteams-copaw-worker:v1.2.3")

	cfg := LoadConfig()

	for name, got := range map[string]string{
		"docker":  cfg.DockerConfig().CopawWorkerImage,
		"k8s":     cfg.K8sConfig().CopawWorkerImage,
		"sandbox": cfg.SandboxConfig().CopawWorkerImage,
	} {
		if want := "private.registry.example/agentteams-copaw-worker:v1.2.3"; got != want {
			t.Fatalf("%s CopawWorkerImage = %q, want %q", name, got, want)
		}
	}
}

func TestLoadConfigPanicsOnInvalidManagerSpec(t *testing.T) {
	t.Setenv("AGENTTEAMS_MANAGER_SPEC", "{")

	defer func() {
		if recover() == nil {
			t.Fatal("LoadConfig() did not panic on invalid AGENTTEAMS_MANAGER_SPEC")
		}
	}()

	_ = LoadConfig()
}

func TestLoadConfigConsoleHostPortRangeDefaults(t *testing.T) {
	t.Setenv("AGENTTEAMS_CONSOLE_HOST_PORT_MIN", "")
	t.Setenv("AGENTTEAMS_CONSOLE_HOST_PORT_MAX", "")

	cfg := LoadConfig()
	if got, want := cfg.ConsoleHostPortMin, 10000; got != want {
		t.Fatalf("ConsoleHostPortMin = %d, want %d", got, want)
	}
	if got, want := cfg.ConsoleHostPortMax, 20000; got != want {
		t.Fatalf("ConsoleHostPortMax = %d, want %d", got, want)
	}
	dockerCfg := cfg.DockerConfig()
	if dockerCfg.ConsoleHostPortMin != cfg.ConsoleHostPortMin || dockerCfg.ConsoleHostPortMax != cfg.ConsoleHostPortMax {
		t.Fatalf("DockerConfig console range = %d-%d, want %d-%d",
			dockerCfg.ConsoleHostPortMin, dockerCfg.ConsoleHostPortMax, cfg.ConsoleHostPortMin, cfg.ConsoleHostPortMax)
	}
}

func TestLoadConfigConsoleHostPortRangeOverride(t *testing.T) {
	t.Setenv("AGENTTEAMS_CONSOLE_HOST_PORT_MIN", " 15000 ")
	t.Setenv("AGENTTEAMS_CONSOLE_HOST_PORT_MAX", "15099")

	cfg := LoadConfig()
	if got, want := cfg.ConsoleHostPortMin, 15000; got != want {
		t.Fatalf("ConsoleHostPortMin = %d, want %d", got, want)
	}
	if got, want := cfg.ConsoleHostPortMax, 15099; got != want {
		t.Fatalf("ConsoleHostPortMax = %d, want %d", got, want)
	}
	dockerCfg := cfg.DockerConfig()
	if dockerCfg.ConsoleHostPortMin != 15000 || dockerCfg.ConsoleHostPortMax != 15099 {
		t.Fatalf("DockerConfig console range = %d-%d, want 15000-15099",
			dockerCfg.ConsoleHostPortMin, dockerCfg.ConsoleHostPortMax)
	}
}

func TestLoadConfigConsoleHostPortRangeBoundaries(t *testing.T) {
	t.Setenv("AGENTTEAMS_CONSOLE_HOST_PORT_MIN", "1")
	t.Setenv("AGENTTEAMS_CONSOLE_HOST_PORT_MAX", "65535")

	cfg := LoadConfig()
	if cfg.ConsoleHostPortMin != 1 || cfg.ConsoleHostPortMax != 65535 {
		t.Fatalf("console range = %d-%d, want 1-65535", cfg.ConsoleHostPortMin, cfg.ConsoleHostPortMax)
	}
}

func TestLoadConfigPanicsOnInvalidConsoleHostPortRange(t *testing.T) {
	cases := []struct {
		name     string
		min, max string
	}{
		{name: "min zero", min: "0", max: "20000"},
		{name: "max out of range", min: "10000", max: "65536"},
		{name: "non-integer", min: "abc", max: "20000"},
		{name: "min greater than max", min: "20000", max: "10000"},
		{name: "min only exceeds default max", min: "30000", max: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_CONSOLE_HOST_PORT_MIN", tc.min)
			t.Setenv("AGENTTEAMS_CONSOLE_HOST_PORT_MAX", tc.max)

			defer func() {
				if recover() == nil {
					t.Fatal("LoadConfig() did not panic on invalid console host port range")
				}
			}()
			_ = LoadConfig()
		})
	}
}

func TestLoadConfigAIGatewayEndpointOverride(t *testing.T) {
	t.Setenv("AGENTTEAMS_APIG_ENDPOINT", "apig-vpc.cn-hangzhou.aliyuncs.com")

	cfg := LoadConfig()
	if cfg.AIGatewayConfig().Endpoint != "apig-vpc.cn-hangzhou.aliyuncs.com" {
		t.Fatalf("AIGatewayConfig().Endpoint = %q", cfg.AIGatewayConfig().Endpoint)
	}
}

func TestLoadConfigPrefersAbstractInfraEnv(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "incluster")
	t.Setenv("AGENTTEAMS_AI_GATEWAY_ADMIN_URL", "http://higress-admin.example.com:8001")
	t.Setenv("AGENTTEAMS_FS_BUCKET", "agentteams-fs")
	t.Setenv("AGENTTEAMS_FS_ENDPOINT", "http://fs.example.com:9000")
	t.Setenv("AGENTTEAMS_STORAGE_PREFIX", "teams/demo")
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.example.com:8090")
	t.Setenv("AGENTTEAMS_AI_GATEWAY_URL", "http://aigw.example.com:8080")
	t.Setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.com:8080")

	cfg := LoadConfig()

	if cfg.HigressBaseURL != "http://higress-admin.example.com:8001" {
		t.Fatalf("HigressBaseURL = %q, want abstract admin URL", cfg.HigressBaseURL)
	}
	if cfg.OSSBucket != "agentteams-fs" {
		t.Fatalf("OSSBucket = %q, want %q", cfg.OSSBucket, "agentteams-fs")
	}
	if cfg.WorkerEnv.FSBucket != "agentteams-fs" {
		t.Fatalf("WorkerEnv.FSBucket = %q, want %q", cfg.WorkerEnv.FSBucket, "agentteams-fs")
	}
	if cfg.WorkerEnv.FSEndpoint != "http://fs.example.com:9000" {
		t.Fatalf("WorkerEnv.FSEndpoint = %q, want %q", cfg.WorkerEnv.FSEndpoint, "http://fs.example.com:9000")
	}
}

func TestMatrixConfigIncludesAppServicePushURL(t *testing.T) {
	cfg := &Config{
		MatrixAppServicePushURL: appServicePushURL("http://controller.example.com:8090/"),
	}

	if got, want := cfg.MatrixConfig().AppServicePushURL, "http://controller.example.com:8090"; got != want {
		t.Fatalf("AppServicePushURL = %q, want %q", got, want)
	}
}

func TestLoadConfigUsesMatrixAppServiceControllerURLOverride(t *testing.T) {
	t.Setenv("AGENTTEAMS_MATRIX_APPSERVICE_CONTROLLER_URL", "http://matrix-facing-controller:8090/")

	cfg := LoadConfig()

	if got, want := cfg.MatrixConfig().AppServicePushURL, "http://matrix-facing-controller:8090"; got != want {
		t.Fatalf("AppServicePushURL = %q, want %q", got, want)
	}
}

func TestLoadConfigUsesSharedAdminCredentialsForHigress(t *testing.T) {
	t.Setenv("AGENTTEAMS_ADMIN_USER", "shared-admin")
	t.Setenv("AGENTTEAMS_ADMIN_PASSWORD", "shared-secret")

	cfg := LoadConfig()

	if cfg.HigressAdminUser != "shared-admin" {
		t.Fatalf("HigressAdminUser = %q, want %q", cfg.HigressAdminUser, "shared-admin")
	}
	if cfg.HigressAdminPassword != "shared-secret" {
		t.Fatalf("HigressAdminPassword = %q, want %q", cfg.HigressAdminPassword, "shared-secret")
	}
}

func TestGatewayConfigAllowsDefaultAdminFallbackOnlyInEmbedded(t *testing.T) {
	t.Run("embedded", func(t *testing.T) {
		t.Setenv("AGENTTEAMS_KUBE_MODE", "embedded")
		cfg := LoadConfig()
		if !cfg.GatewayConfig().AllowDefaultAdminFallback {
			t.Fatal("expected embedded gateway config to allow default admin fallback")
		}
	})

	t.Run("incluster", func(t *testing.T) {
		t.Setenv("AGENTTEAMS_KUBE_MODE", "incluster")
		cfg := LoadConfig()
		if cfg.GatewayConfig().AllowDefaultAdminFallback {
			t.Fatal("expected incluster gateway config to disable default admin fallback")
		}
	})
}

func TestManagerAgentEnvForwardsAbstractInfraEnv(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "incluster")
	t.Setenv("AGENTTEAMS_MINIO_USER", "root")
	t.Setenv("AGENTTEAMS_MINIO_PASSWORD", "secret")
	t.Setenv("AGENTTEAMS_AI_GATEWAY_ADMIN_URL", "http://higress-admin.example.com:8001")
	t.Setenv("AGENTTEAMS_FS_BUCKET", "agentteams-fs")
	t.Setenv("AGENTTEAMS_FS_ENDPOINT", "http://fs.example.com:9000")
	t.Setenv("AGENTTEAMS_STORAGE_PREFIX", "teams/demo")
	t.Setenv("AGENTTEAMS_AI_GATEWAY_URL", "http://aigw.example.com:8080")
	t.Setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.com:8080")
	t.Setenv("AGENTTEAMS_NPM_REGISTRY", "http://npm.internal.example/")

	cfg := LoadConfig()
	env := cfg.ManagerAgentEnv()

	for key, want := range map[string]string{
		"AGENTTEAMS_AI_GATEWAY_ADMIN_URL": "http://higress-admin.example.com:8001",
		"AGENTTEAMS_MATRIX_URL":           "http://matrix.example.com:8080",
		"AGENTTEAMS_AI_GATEWAY_URL":       "http://aigw.example.com:8080",
		"AGENTTEAMS_FS_ENDPOINT":          "http://fs.example.com:9000",
		"AGENTTEAMS_FS_BUCKET":            "agentteams-fs",
		"AGENTTEAMS_STORAGE_PREFIX":       "teams/demo",
		"AGENTTEAMS_FS_ACCESS_KEY":        "root",
		"AGENTTEAMS_FS_SECRET_KEY":        "secret",
		"NPM_CONFIG_REGISTRY":             "http://npm.internal.example/",
	} {
		if got := env[key]; got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	for _, legacyKey := range []string{
		"HIGRESS_BASE_URL",
		"AGENTTEAMS_MINIO_ENDPOINT",
		"AGENTTEAMS_MINIO_BUCKET",
		"AGENTTEAMS_HIGRESS_ADMIN_USER",
		"AGENTTEAMS_HIGRESS_ADMIN_PASSWORD",
	} {
		if _, ok := env[legacyKey]; ok {
			t.Fatalf("unexpected legacy env %s in ManagerAgentEnv", legacyKey)
		}
	}
}

func TestLoadConfigNPMRegistryIsTrimmedAndForwarded(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "incluster")
	t.Setenv("AGENTTEAMS_NPM_REGISTRY", "  http://npm.internal.example/  ")

	cfg := LoadConfig()
	if got, want := cfg.WorkerEnv.NPMRegistry, "http://npm.internal.example/"; got != want {
		t.Fatalf("WorkerEnv.NPMRegistry = %q, want %q", got, want)
	}
	if got, want := cfg.ManagerAgentEnv()["NPM_CONFIG_REGISTRY"], "http://npm.internal.example/"; got != want {
		t.Fatalf("ManagerAgentEnv NPM_CONFIG_REGISTRY = %q, want %q", got, want)
	}
}

func TestLoadConfigDisablesAutoPrefix(t *testing.T) {
	t.Setenv("AGENTTEAMS_RESOURCE_AUTOPREFIX", "false")
	t.Setenv("AGENTTEAMS_RESOURCE_PREFIX", "agentteams-")

	cfg := LoadConfig()

	if cfg.ResourceAutoPrefix {
		t.Fatal("ResourceAutoPrefix = true, want false")
	}
	if cfg.ResourcePrefix != "" {
		t.Fatalf("ResourcePrefix = %q, want empty", cfg.ResourcePrefix)
	}
	if cfg.ContainerPrefix != "" {
		t.Fatalf("ContainerPrefix = %q, want empty", cfg.ContainerPrefix)
	}
}

func TestLoadConfigAutoPrefixDisabledKeepsExplicitContainerPrefix(t *testing.T) {
	t.Setenv("AGENTTEAMS_RESOURCE_AUTOPREFIX", "false")
	t.Setenv("AGENTTEAMS_PROXY_CONTAINER_PREFIX", "custom-worker-")

	cfg := LoadConfig()

	if cfg.ContainerPrefix != "custom-worker-" {
		t.Fatalf("ContainerPrefix = %q, want %q", cfg.ContainerPrefix, "custom-worker-")
	}
}

func TestFreshRuntimeDefaultsKeepManagerAndWorkerIndependent(t *testing.T) {
	t.Setenv("AGENTTEAMS_MANAGER_RUNTIME", "")
	t.Setenv("AGENTTEAMS_DEFAULT_WORKER_RUNTIME", "")
	cfg := LoadConfig()
	if cfg.ManagerRuntime != "qwenpaw" || cfg.DefaultWorkerRuntime != "codex" {
		t.Fatalf("fresh defaults: manager=%q worker=%q", cfg.ManagerRuntime, cfg.DefaultWorkerRuntime)
	}
	t.Setenv("AGENTTEAMS_MANAGER_RUNTIME", "hermes")
	t.Setenv("AGENTTEAMS_DEFAULT_WORKER_RUNTIME", "openclaw")
	cfg = LoadConfig()
	if cfg.ManagerRuntime != "hermes" || cfg.DefaultWorkerRuntime != "openclaw" {
		t.Fatalf("explicit saved choices were changed: manager=%q worker=%q", cfg.ManagerRuntime, cfg.DefaultWorkerRuntime)
	}
}

func TestNativeManagerOmitsGatewayDefault(t *testing.T) {
	t.Setenv("AGENTTEAMS_MANAGER_RUNTIME", "antigravity")
	t.Setenv("AGENTTEAMS_DEFAULT_MODEL", "worker-only")
	cfg := LoadConfig()
	if cfg.ManagerModel != "" || cfg.DefaultModel != "worker-only" {
		t.Fatalf("manager=%q default=%q", cfg.ManagerModel, cfg.DefaultModel)
	}
}

// The ReMe replay must not reuse AGENTTEAMS_SERVICE_URL: setting that field
// makes the unified-entry initializer point the /api gateway route at the
// service, which drops every API route the service does not serve itself
// (memory / ops / version / ...). The replay keeps its own env.
func TestLoadConfigReMeServiceURLIsSeparateFromServiceURL(t *testing.T) {
	t.Setenv("AGENTTEAMS_KUBE_MODE", "embedded")
	t.Setenv("AGENTTEAMS_SERVICE_URL", "")
	t.Setenv("AGENTTEAMS_CONTROLLER_REME_SERVICE_URL", "http://reme.internal:18080")

	cfg := LoadConfig()
	if cfg.ReMeServiceURL != "http://reme.internal:18080" {
		t.Fatalf("ReMeServiceURL = %q", cfg.ReMeServiceURL)
	}
	if cfg.ServiceURL != "" {
		t.Fatalf("ServiceURL = %q, want empty (unified-entry /api must stay on the controller)", cfg.ServiceURL)
	}
}

func TestServiceManagerCutoverFlag(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_MANAGER_CUTOVER", "true")
	if !LoadConfig().ServiceManagerCutover {
		t.Fatal("ServiceManagerCutover = false with env true")
	}
	t.Setenv("AGENTTEAMS_SERVICE_MANAGER_CUTOVER", "false")
	if LoadConfig().ServiceManagerCutover {
		t.Fatal("ServiceManagerCutover = true with env false")
	}
}

func TestServiceWorkerReadCutoverFlag(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_WORKER_READ_CUTOVER", "true")
	if !LoadConfig().ServiceWorkerReadCutover {
		t.Fatal("ServiceWorkerReadCutover = false with env true")
	}
	t.Setenv("AGENTTEAMS_SERVICE_WORKER_READ_CUTOVER", "false")
	if LoadConfig().ServiceWorkerReadCutover {
		t.Fatal("ServiceWorkerReadCutover = true with env false")
	}
}

func TestServiceTeamHumanReadCutoverFlags(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_TEAM_READ_CUTOVER", "true")
	t.Setenv("AGENTTEAMS_SERVICE_HUMAN_READ_CUTOVER", "true")
	cfg := LoadConfig()
	if !cfg.ServiceTeamReadCutover || !cfg.ServiceHumanReadCutover {
		t.Fatal("team/human read cutover flags not loaded")
	}
	t.Setenv("AGENTTEAMS_SERVICE_TEAM_READ_CUTOVER", "false")
	t.Setenv("AGENTTEAMS_SERVICE_HUMAN_READ_CUTOVER", "false")
	cfg = LoadConfig()
	if cfg.ServiceTeamReadCutover || cfg.ServiceHumanReadCutover {
		t.Fatal("team/human read cutover flags not disabled")
	}
}

func TestServiceHumanWriteCutoverFlag(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_HUMAN_WRITE_CUTOVER", "true")
	if !LoadConfig().ServiceHumanWriteCutover {
		t.Fatal("ServiceHumanWriteCutover = false with env true")
	}
	t.Setenv("AGENTTEAMS_SERVICE_HUMAN_WRITE_CUTOVER", "false")
	if LoadConfig().ServiceHumanWriteCutover {
		t.Fatal("ServiceHumanWriteCutover = true with env false")
	}
}

func TestServiceTeamWriteCutoverFlag(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_TEAM_WRITE_CUTOVER", "true")
	if !LoadConfig().ServiceTeamWriteCutover {
		t.Fatal("ServiceTeamWriteCutover = false with env true")
	}
	t.Setenv("AGENTTEAMS_SERVICE_TEAM_WRITE_CUTOVER", "false")
	if LoadConfig().ServiceTeamWriteCutover {
		t.Fatal("ServiceTeamWriteCutover = true with env false")
	}
}

func TestServiceWorkerWriteCutoverFlag(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_WORKER_WRITE_CUTOVER", "true")
	if !LoadConfig().ServiceWorkerWriteCutover {
		t.Fatal("ServiceWorkerWriteCutover = false with env true")
	}
	t.Setenv("AGENTTEAMS_SERVICE_WORKER_WRITE_CUTOVER", "false")
	if LoadConfig().ServiceWorkerWriteCutover {
		t.Fatal("ServiceWorkerWriteCutover = true with env false")
	}
}

func TestServiceModelAccessTableCutoverFlag(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER", "true")
	if !LoadConfig().ServiceModelAccessTableCutover {
		t.Fatal("ServiceModelAccessTableCutover = false with env true")
	}
	t.Setenv("AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER", "false")
	if LoadConfig().ServiceModelAccessTableCutover {
		t.Fatal("ServiceModelAccessTableCutover = true with env false")
	}
}


// TestServiceModelAccessTableCutoverDefaultOn pins the R3-1 default: the
// model-grant tables live in res.model_access_tables, so the service path is
// the default and the legacy CRD path is rollback-only (explicit false).
func TestServiceModelAccessTableCutoverDefaultOn(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER", "")
	if !LoadConfig().ServiceModelAccessTableCutover {
		t.Fatal("ServiceModelAccessTableCutover default = false, want true (R3-1)")
	}
}

func TestLoadConfigTaskDispatchRequireMatrixReady(t *testing.T) {
	t.Setenv("AGENTTEAMS_TASK_DISPATCH_REQUIRE_MATRIX_READY", "true")
	if cfg := LoadConfig(); !cfg.TaskDispatchRequireMatrixReady {
		t.Fatal("expected TaskDispatchRequireMatrixReady=true when env is true")
	}
	t.Setenv("AGENTTEAMS_TASK_DISPATCH_REQUIRE_MATRIX_READY", "false")
	if cfg := LoadConfig(); cfg.TaskDispatchRequireMatrixReady {
		t.Fatal("expected TaskDispatchRequireMatrixReady=false when env is false")
	}
}

