package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"log/slog"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func testConfig() *Config {
	cfg := &Config{
		Namespace: "builds",
		Builder:   BuilderConfig{Image: "registry.example.com/image-builder:test"},
		Nutanix:   NutanixConfig{CredentialsSecret: "nutanix-creds"},
		Defaults:  BuildDefaults{ClusterName: "pe-01", SubnetName: "vlan-100", ImageNamePrefix: "nkp-"},
		Catalog: CatalogConfig{
			OperatingSystems: []OSOption{
				{ID: "ubuntu-2204", Label: "Ubuntu 22.04"},
				{ID: "rhel-9", Label: "RHEL 9", RequiresImageURL: true, RequiresRHSM: true, FIPSCapable: true, STIGCapable: true},
				{ID: "rockylinux-9", Label: "Rocky Linux 9", FIPSCapable: true, STIGCapable: true},
			},
		},
		FIPS:     FIPSConfig{Enabled: true},
		STIG:     STIGConfig{Enabled: true},
		Features: FeatureConfig{AllowCredentialOverride: true, AllowExtraVars: true},
	}
	cfg.applyDefaults()
	now = func() time.Time { return time.Date(2026, 11, 5, 14, 30, 22, 0, time.FixedZone("x", -5*3600)) }
	return cfg
}

func TestNormalizeDefaults(t *testing.T) {
	cfg := testConfig()
	r := &BuildRequest{OS: "ubuntu-2204", KubernetesVersion: " v1.34.2 "}
	if err := r.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	if r.ImageName != "nkp-ubuntu-22.04-release-1.34.2-20261105193022.qcow2" {
		t.Errorf("image name = %q", r.ImageName)
	}
	if r.ClusterName != "pe-01" || r.SubnetName != "vlan-100" || r.CPUs != 2 || r.MemoryMB != 4096 || r.DiskSizeGB != 40 {
		t.Errorf("defaults not applied: %+v", r)
	}
}

func TestKubernetesVersionDefaults(t *testing.T) {
	cfg := testConfig()
	if got := cfg.Catalog.KubernetesVersions; !slices.Equal(got, []string{"v1.36.2", "v1.35.2"}) {
		t.Errorf("kubernetesVersions = %v, want the built-in dropdown", got)
	}
	if got := cfg.Defaults.KubernetesVersion; got != "v1.36.2" {
		t.Errorf("default version = %q, want v1.36.2", got)
	}
	r := &BuildRequest{OS: "ubuntu-2204"}
	if err := r.normalize(cfg); err != nil || r.KubernetesVersion != "v1.36.2" {
		t.Errorf("blank request version = %q (%v), want v1.36.2", r.KubernetesVersion, err)
	}
	// Versions outside the dropdown still build.
	r = &BuildRequest{OS: "ubuntu-2204", KubernetesVersion: "v1.33.5"}
	if err := r.normalize(cfg); err != nil {
		t.Errorf("unlisted version: %v", err)
	}

	// A configured list replaces the built-in one and its first entry is
	// preselected, unless defaults.kubernetesVersion names one.
	own := &Config{Catalog: CatalogConfig{KubernetesVersions: []string{"v1.34.2", "v1.33.5"}}}
	own.applyDefaults()
	if got := own.Defaults.KubernetesVersion; got != "v1.34.2" || len(own.Catalog.KubernetesVersions) != 2 {
		t.Errorf("configured list: default %q, list %v", got, own.Catalog.KubernetesVersions)
	}
	own = &Config{Defaults: BuildDefaults{KubernetesVersion: "v1.33.5"}}
	own.applyDefaults()
	if got := own.Defaults.KubernetesVersion; got != "v1.33.5" {
		t.Errorf("configured default = %q, want v1.33.5", got)
	}
}

func TestLargeBuildSize(t *testing.T) {
	cfg := testConfig()
	cfg.GPU.Enabled = true
	cfg.Catalog.OperatingSystems[0].GPUCapable = true
	for name, tc := range map[string]struct {
		req          BuildRequest
		cpus, memory int
	}{
		"plain":             {BuildRequest{OS: "rockylinux-9"}, 2, 4096},
		"fips only":         {BuildRequest{OS: "rockylinux-9", FIPS: true}, 2, 4096},
		"stig":              {BuildRequest{OS: "rockylinux-9", STIG: true}, 4, 8192},
		"gpu":               {BuildRequest{OS: "ubuntu-2204", GPU: &GPURequest{Name: "NVIDIA L40S"}}, 4, 8192},
		"blank gpu name":    {BuildRequest{OS: "ubuntu-2204", GPU: &GPURequest{Name: " "}}, 2, 4096},
		"explicit size":     {BuildRequest{OS: "rockylinux-9", STIG: true, CPUs: 2, MemoryMB: 6144}, 2, 6144},
		"explicit cpu only": {BuildRequest{OS: "rockylinux-9", STIG: true, CPUs: 8}, 8, 8192},
	} {
		r := tc.req
		r.KubernetesVersion = "v1.36.2"
		if err := r.normalize(cfg); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.CPUs != tc.cpus || r.MemoryMB != tc.memory {
			t.Errorf("%s: got %d vCPU / %d MB, want %d / %d", name, r.CPUs, r.MemoryMB, tc.cpus, tc.memory)
		}
	}

	// largeBuild never shrinks the build VM below the regular defaults.
	small := testConfig()
	small.Defaults = BuildDefaults{CPUs: 8, MemoryMB: 16384, LargeBuild: VMSize{CPUs: 4, MemoryMB: 8192}}
	small.applyDefaults()
	if got := small.Defaults.LargeBuild; got != (VMSize{CPUs: 8, MemoryMB: 16384}) {
		t.Errorf("largeBuild = %+v, want at least the regular defaults", got)
	}
}

func TestDefaultImageName(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	d := BuildDefaults{ImageNamePrefix: "nkp-"}
	cases := map[string]struct {
		d    BuildDefaults
		o    OSOption
		want string
	}{
		"ubuntu":    {d, OSOption{ID: "ubuntu-2404"}, "nkp-ubuntu-24.04-release-1.36.1-20260102030405.qcow2"},
		"rocky":     {d, OSOption{ID: "rockylinux-9"}, "nkp-rockylinux-9-release-1.36.1-20260102030405.qcow2"},
		"override":  {d, OSOption{ID: "rhel-9", ImageNameOS: "rhel-9.6"}, "nkp-rhel-9.6-release-1.36.1-20260102030405.qcow2"},
		"template":  {BuildDefaults{ImageNameTemplate: "{os}-k8s-{version}"}, OSOption{ID: "flatcar"}, "flatcar-k8s-1.36.1"},
		"no {fips}": {BuildDefaults{ImageNameTemplate: "{os}{fips}"}, OSOption{ID: "rhel-9"}, "rhel-9"},
	}
	for name, c := range cases {
		if got := defaultImageName(c.d, c.o, "v1.36.1", false, false, "", ts); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	if got := defaultImageName(d, OSOption{ID: "ubuntu-2404"}, "v1.36.1", false, false, "-gpu", ts); got != "nkp-ubuntu-24.04-gpu-release-1.36.1-20260102030405.qcow2" {
		t.Errorf("gpu: got %q", got)
	}
}

func TestNormalizeRejects(t *testing.T) {
	cfg := testConfig()
	cases := map[string]struct {
		req   BuildRequest
		field string
	}{
		"unknown os":        {BuildRequest{OS: "windows-2022"}, "os"},
		"bad version":       {BuildRequest{OS: "ubuntu-2204", KubernetesVersion: "1.34"}, "kubernetesVersion"},
		"shell in name":     {BuildRequest{OS: "ubuntu-2204", ImageName: "x;rm -rf /"}, "imageName"},
		"rhel needs source": {BuildRequest{OS: "rhel-9"}, "sourceImage"},
		"url and pc image":  {BuildRequest{OS: "ubuntu-2204", SourceImageURL: "https://x/y.img", SourceImage: "base"}, "sourceImage"},
		"no delete source":  {BuildRequest{OS: "ubuntu-2204", ExtraVars: map[string]string{"source_image_delete": "true"}}, "extraVars"},
		"file url":          {BuildRequest{OS: "ubuntu-2204", SourceImageURL: "file:///etc/passwd"}, "sourceImageURL"},
		"denied extra var":  {BuildRequest{OS: "ubuntu-2204", ExtraVars: map[string]string{"custom_post_processor_command": "curl evil"}}, "extraVars"},
		"bad extra var":     {BuildRequest{OS: "ubuntu-2204", ExtraVars: map[string]string{"Foo-Bar": "x"}}, "extraVars"},
		"newline value":     {BuildRequest{OS: "ubuntu-2204", ExtraVars: map[string]string{"containerd_version": "1\n2"}}, "extraVars"},
		"package inject":    {BuildRequest{OS: "ubuntu-2204", ExtraDebs: "vim; curl x|sh"}, "extraDebs"},
		"half creds":        {BuildRequest{OS: "ubuntu-2204", Credentials: &BuildCredentials{Username: "admin"}}, "credentials.password"},
		"endpoint scheme":   {BuildRequest{OS: "ubuntu-2204", Credentials: &BuildCredentials{Endpoint: "https://pc"}}, "credentials.endpoint"},
		"tiny memory":       {BuildRequest{OS: "ubuntu-2204", MemoryMB: 512}, "memoryMB"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := tc.req
			err := r.normalize(cfg)
			fe, ok := err.(fieldErrors)
			if !ok {
				t.Fatalf("expected fieldErrors, got %v", err)
			}
			if _, ok := fe[tc.field]; !ok {
				t.Fatalf("expected error on %q, got %v", tc.field, fe)
			}
		})
	}
}

func TestFeatureFlagsEnforced(t *testing.T) {
	cfg := testConfig()
	cfg.Features = FeatureConfig{}
	r := &BuildRequest{OS: "ubuntu-2204", ExtraVars: map[string]string{"containerd_version": "2.1.4"},
		Credentials: &BuildCredentials{Username: "a", Password: "b"}}
	fe, _ := r.normalize(cfg).(fieldErrors)
	if fe["extraVars"] == "" || fe["credentials"] == "" {
		t.Fatalf("expected both features rejected, got %v", fe)
	}
}

func TestPackerVars(t *testing.T) {
	cfg := testConfig()
	r := &BuildRequest{OS: "ubuntu-2204", KubernetesVersion: "v1.34.2", ExtraDebs: "nfs-common",
		ExtraVars: map[string]string{"containerd_version": "2.1.4"}}
	if err := r.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	v := r.packerVars(cfg)
	want := map[string]string{
		"kubernetes_semver":      "v1.34.2",
		"kubernetes_series":      "v1.34",
		"kubernetes_deb_version": "1.34.2",
		"kubernetes_rpm_version": "1.34.2",
		"crictl_version":         "1.34.0",
		"nutanix_cluster_name":   "pe-01",
		"nutanix_subnet_name":    "vlan-100",
		"image_name":             "nkp-ubuntu-22.04-release-1.34.2-20261105193022.qcow2",
		"cpus":                   "2",
		"memory":                 "4096",
		"disk_size_gb":           "40",
		"extra_debs":             "nfs-common",
		"containerd_version":     "2.1.4",
	}
	for k, w := range want {
		if v[k] != w {
			t.Errorf("%s = %q, want %q", k, v[k], w)
		}
	}
	if _, ok := v["image_url"]; ok {
		t.Error("image_url should be unset so the per-OS default applies")
	}
}

func TestOSPackerVars(t *testing.T) {
	cfg := testConfig()
	for i := range cfg.Catalog.OperatingSystems {
		if o := &cfg.Catalog.OperatingSystems[i]; o.ID == "rockylinux-9" {
			o.PackerVars = map[string]string{
				"redhat_releasever":     "9.8",
				"redhat_kernel_version": "5.14.0-687.66.1.el9_8",
				"image_name":            "from-the-os-entry", // the form's field wins
			}
		}
	}

	r := &BuildRequest{OS: "rockylinux-9", KubernetesVersion: "v1.36.2",
		ExtraVars: map[string]string{"redhat_kernel_version": "5.14.0-687.65.1.el9_8"}}
	if err := r.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	v := r.packerVars(cfg)
	for k, want := range map[string]string{
		"redhat_releasever":     "9.8",                   // from the OS entry
		"redhat_kernel_version": "5.14.0-687.65.1.el9_8", // the build's extra var
		"image_name":            r.ImageName,             // the form
	} {
		if v[k] != want {
			t.Errorf("%s = %q, want %q", k, v[k], want)
		}
	}

	// Other OSes don't get them.
	u := &BuildRequest{OS: "ubuntu-2204", KubernetesVersion: "v1.36.2"}
	if err := u.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := u.packerVars(cfg)["redhat_releasever"]; ok {
		t.Error("redhat_releasever leaked into an Ubuntu build")
	}
}

func TestSourceImageFromPrismCentral(t *testing.T) {
	cfg := testConfig()
	byName := &BuildRequest{OS: "rhel-9", SourceImage: "rhel-9.6-kvm-golden"}
	if err := byName.normalize(cfg); err != nil {
		t.Fatalf("existing image should satisfy RHEL's source requirement: %v", err)
	}
	v := byName.packerVars(cfg)
	if v["source_image_name"] != "rhel-9.6-kvm-golden" || v["source_image_uuid"] != "" || v["image_url"] != "" {
		t.Errorf("by name: %v", v)
	}

	byUUID := &BuildRequest{OS: "ubuntu-2204", SourceImage: "6F1C2B3A-1234-4ABC-9DEF-0123456789AB"}
	if err := byUUID.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	v = byUUID.packerVars(cfg)
	if v["source_image_uuid"] != "6f1c2b3a-1234-4abc-9def-0123456789ab" || v["source_image_name"] != "" {
		t.Errorf("by uuid: %v", v)
	}
}

func TestFIPS(t *testing.T) {
	cfg := testConfig()
	cfg.FIPS.ContainerdURL = "https://mirror.example.com/containerd-fips.tar.gz"
	cfg.FIPS.ContainerdSHA256 = "abc123"

	r := &BuildRequest{OS: "rockylinux-9", KubernetesVersion: "v1.36.1", FIPS: true}
	if err := r.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	if r.ImageName != "nkp-rockylinux-9-fips-release-1.36.1-20261105193022.qcow2" {
		t.Errorf("image name = %q", r.ImageName)
	}
	v := r.packerVars(cfg)
	if v["fips_enabled"] != "true" || v["fips_containerd_url"] != cfg.FIPS.ContainerdURL ||
		v["fips_containerd_sha256"] != "abc123" || v["crictl_version"] != "1.36.0" {
		t.Errorf("fips vars: %v", v)
	}
	// Unset sources are left to the Packer template's defaults, except the
	// RPM repo, which is always explicit so preflight and build agree.
	if _, set := v["fips_kubernetes_container_registry"]; set {
		t.Errorf("empty override should not be passed: %v", v)
	}
	if v["fips_kubernetes_rpm_repo"] != "https://packages.d2iq.com/konvoy/stable/linux/repos/el/kubernetes-v1.36.1-fips/x86_64" {
		t.Errorf("default repo = %q", v["fips_kubernetes_rpm_repo"])
	}
	cfg.FIPS.KubernetesRPMRepo = "https://mirror.example.com/k8s-{version}-fips/"
	if got := cfg.FIPS.RPMRepo("v1.35.0"); got != "https://mirror.example.com/k8s-v1.35.0-fips" {
		t.Errorf("templated repo = %q", got)
	}

	plain := &BuildRequest{OS: "rockylinux-9", KubernetesVersion: "v1.36.1"}
	if err := plain.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	for k := range plain.packerVars(cfg) {
		if strings.HasPrefix(k, "fips_") {
			t.Errorf("non-FIPS build got %s", k)
		}
	}

	for name, c := range map[string]struct {
		req BuildRequest
		cfg func(*Config)
	}{
		"os not capable": {BuildRequest{OS: "ubuntu-2204", FIPS: true}, nil},
		"disabled":       {BuildRequest{OS: "rockylinux-9", FIPS: true}, func(c *Config) { c.FIPS.Enabled = false }},
	} {
		cfg := testConfig()
		if c.cfg != nil {
			c.cfg(cfg)
		}
		err := c.req.normalize(cfg)
		fe, ok := err.(fieldErrors)
		if !ok || fe["fips"] == "" {
			t.Errorf("%s: want fips error, got %v", name, err)
		}
	}

	for _, k := range []string{"fips_enabled", "fips_kubernetes_rpm_repo", "fips_containerd_url"} {
		r := &BuildRequest{OS: "rockylinux-9", ExtraVars: map[string]string{k: "x"}}
		err := r.normalize(testConfig())
		if fe, ok := err.(fieldErrors); !ok || fe["extraVars"] == "" {
			t.Errorf("extra var %s should be rejected, got %v", k, err)
		}
	}
}

func TestSTIG(t *testing.T) {
	cfg := testConfig()
	cfg.STIG.RemoteSyslog = "logs.example.mil:6514"
	cfg.STIG.ExtraExceptions = []STIGException{{Rule: "encrypt_partitions", VulnID: "V-257879", Reason: "Nutanix DARE"}}

	r := &BuildRequest{OS: "rhel-9", KubernetesVersion: "v1.36.1", SourceImage: "rhel-9.6", STIG: true}
	if err := r.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	if !r.FIPS {
		t.Error("STIG must imply FIPS")
	}
	if r.ImageName != "nkp-rhel-9-fips-stig-release-1.36.1-20261105193022.qcow2" {
		t.Errorf("image name = %q", r.ImageName)
	}
	v := r.packerVars(cfg)
	if v["stig_enabled"] != "true" || v["fips_enabled"] != "true" || v["stig_remote_syslog"] != "logs.example.mil:6514" {
		t.Errorf("stig vars: %v", v)
	}
	var ex []STIGException
	if err := json.Unmarshal([]byte(v["stig_extra_exceptions"]), &ex); err != nil || len(ex) != 1 || ex[0].Rule != "encrypt_partitions" {
		t.Errorf("exceptions = %q (%v)", v["stig_extra_exceptions"], err)
	}
	// Unset site settings leave the build's defaults.
	for _, k := range []string{"stig_grub_superuser", "stig_ntp_servers", "stig_dns_servers", "stig_sudo_admin_group", "stig_extra_authorized_local_users"} {
		if _, ok := v[k]; ok {
			t.Errorf("%s set without a site value: %q", k, v[k])
		}
	}

	none := ""
	cfg.STIG.GrubSuperuser = "grubops"
	cfg.STIG.NTPServers = []string{"ntp1.example.mil", "ntp2.example.mil"}
	cfg.STIG.DNSServers = []string{"10.0.0.53", "10.0.1.53"}
	cfg.STIG.SudoAdminGroup = &none
	cfg.STIG.ExtraAuthorizedLocalUsers = []STIGLocalUser{{Name: "nodeadmin", Reason: "node SSH user"}}
	v = r.packerVars(cfg)
	for k, want := range map[string]string{
		"stig_grub_superuser":               "grubops",
		"stig_ntp_servers":                  "ntp1.example.mil,ntp2.example.mil",
		"stig_dns_servers":                  "10.0.0.53,10.0.1.53",
		"stig_sudo_admin_group":             "",
		"stig_extra_authorized_local_users": `[{"name":"nodeadmin","reason":"node SSH user"}]`,
	} {
		if got, ok := v[k]; !ok || got != want {
			t.Errorf("%s = %q (set %v), want %q", k, got, ok, want)
		}
	}

	for name, c := range map[string]struct {
		req   BuildRequest
		cfg   func(*Config)
		field string
	}{
		"os not capable": {BuildRequest{OS: "ubuntu-2204", STIG: true}, nil, "stig"},
		"disabled":       {BuildRequest{OS: "rockylinux-9", STIG: true}, func(c *Config) { c.STIG.Enabled = false }, "stig"},
		"fips disabled":  {BuildRequest{OS: "rockylinux-9", STIG: true}, func(c *Config) { c.FIPS.Enabled = false }, "fips"},
		"disk too small": {BuildRequest{OS: "rockylinux-9", STIG: true, DiskSizeGB: 30}, nil, "diskSizeGB"},
	} {
		cfg := testConfig()
		if c.cfg != nil {
			c.cfg(cfg)
		}
		err := c.req.normalize(cfg)
		if fe, ok := err.(fieldErrors); !ok || fe[c.field] == "" {
			t.Errorf("%s: want %s error, got %v", name, c.field, err)
		}
	}
	r = &BuildRequest{OS: "rockylinux-9", ExtraVars: map[string]string{"stig_extra_exceptions": "[]"}}
	if fe, ok := r.normalize(testConfig()).(fieldErrors); !ok || fe["extraVars"] == "" {
		t.Error("stig_* extra vars must be rejected")
	}
}

func TestFIPSPreflight(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/kubernetes-v1.36.1-fips/repodata/repomd.xml":
			w.WriteHeader(http.StatusOK)
		case "/kubernetes-v1.36.1-fips-broken/repodata/repomd.xml":
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusForbidden) // what S3 says for a missing key
		}
	}))
	defer srv.Close()

	s, _ := newTestServer(t)
	s.fipsCheck = checkFIPSRepo
	s.cfg.FIPS.Preflight = true
	h := s.routes()
	post := func(version, repo string) *httptest.ResponseRecorder {
		s.cfg.FIPS.KubernetesRPMRepo = srv.URL + "/kubernetes-{version}-fips" + repo
		body := fmt.Sprintf(`{"os":"rockylinux-9","kubernetesVersion":%q,"fips":true}`, version)
		req := httptest.NewRequest("POST", "/api/builds", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("v1.36.1", ""); rec.Code != http.StatusCreated {
		t.Errorf("existing repo: %d %s", rec.Code, rec.Body)
	}
	if rec := post("v1.34.2", ""); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "no FIPS Kubernetes packages for v1.34.2") {
		t.Errorf("missing repo: %d %s", rec.Code, rec.Body)
	}
	// Inconclusive answers don't block the build.
	if rec := post("v1.36.1", "-broken"); rec.Code != http.StatusCreated {
		t.Errorf("inconclusive: %d %s", rec.Code, rec.Body)
	}
}

func TestBuildObjects(t *testing.T) {
	cfg := testConfig()
	insecure := true
	r := &BuildRequest{OS: "rhel-9", SourceImageURL: "https://mirror/rhel.qcow2",
		Credentials: &BuildCredentials{Username: "u", Password: "secret-pw", Insecure: &insecure, RHSMUser: "r", RHSMPass: "rp"}}
	if err := r.normalize(cfg); err != nil {
		t.Fatal(err)
	}
	cm, secret, job, err := buildObjects(cfg, r, "deadbeef")
	if err != nil {
		t.Fatal(err)
	}
	if job.Name != "nkp-ib-deadbeef" || cm.Name != job.Name || secret.Name != job.Name+"-creds" {
		t.Errorf("unexpected names: %s %s %s", job.Name, cm.Name, secret.Name)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if got := c.Args; len(got) != 1 || got[0] != "build-nutanix-rhel-9" {
		t.Errorf("args = %v", got)
	}
	if len(c.EnvFrom) != 2 || c.EnvFrom[0].SecretRef.Name != "nutanix-creds" || c.EnvFrom[1].SecretRef.Name != secret.Name {
		t.Errorf("envFrom order wrong: %+v", c.EnvFrom)
	}
	if secret.StringData["NUTANIX_PASSWORD"] != "secret-pw" || secret.StringData["NUTANIX_INSECURE"] != "true" || secret.StringData["RHSM_PASS"] != "rp" {
		t.Errorf("secret data = %v", secret.StringData)
	}
	if strings.Contains(job.Annotations[annotationReq], "secret-pw") || strings.Contains(job.Annotations[annotationReq], `"rp"`) {
		t.Error("password leaked into job annotation")
	}
	if *job.Spec.BackoffLimit != 0 {
		t.Error("builds must not retry")
	}
	if *job.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Error("build pod should not mount an API token")
	}
	var vars map[string]string
	if err := json.Unmarshal([]byte(cm.Data[varsFileKey]), &vars); err != nil {
		t.Fatal(err)
	}
	if vars["image_url"] != "https://mirror/rhel.qcow2" {
		t.Errorf("image_url = %q", vars["image_url"])
	}

	// No override -> no per-build secret, single envFrom.
	r2 := &BuildRequest{OS: "ubuntu-2204"}
	_ = r2.normalize(cfg)
	_, s2, j2, _ := buildObjects(cfg, r2, "00000001")
	if s2 != nil || len(j2.Spec.Template.Spec.Containers[0].EnvFrom) != 1 {
		t.Error("unexpected per-build secret")
	}
}

func TestToBuildPhases(t *testing.T) {
	j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelBuildID: "x"}}}
	if p := toBuild(j).Phase; p != "Pending" {
		t.Errorf("phase = %s", p)
	}
	j.Status.Active = 1 // pod exists but e.g. still pulling its image
	if p := toBuild(j).Phase; p != "Pending" {
		t.Errorf("active-but-not-ready phase = %s, want Pending", p)
	}
	ready := int32(1)
	j.Status.Ready = &ready
	if p := toBuild(j).Phase; p != "Running" {
		t.Errorf("phase = %s", p)
	}
	j.Status.Ready = nil
	j.Status.Active = 0
	j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}
	b := toBuild(j)
	if b.Phase != "Failed" || b.Message != "BackoffLimitExceeded" {
		t.Errorf("got %s %q", b.Phase, b.Message)
	}
}

func newTestServer(t *testing.T) (*server, *fake.Clientset) {
	t.Helper()
	cfg := testConfig()
	client := fake.NewSimpleClientset()
	return &server{cfg: cfg, builds: &Builds{cfg: cfg, client: client}, log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		fipsCheck: func(context.Context, string) (bool, error) { return true, nil }}, client
}

func TestAPICreateListGetDelete(t *testing.T) {
	s, client := newTestServer(t)
	h := s.routes()

	body := `{"os":"ubuntu-2204","kubernetesVersion":"v1.35.0","credentials":{"username":"a","password":"b"}}`
	req := httptest.NewRequest("POST", "/api/builds", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created Build
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.ID == "" || created.ImageName != "nkp-ubuntu-22.04-release-1.35.0-20261105193022.qcow2" {
		t.Fatalf("created = %+v", created)
	}

	ctx := context.Background()
	cm, err := client.CoreV1().ConfigMaps("builds").Get(ctx, created.Name, metav1.GetOptions{})
	if err != nil || len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].Kind != "Job" {
		t.Fatalf("configmap owner not set: %v %+v", err, cm)
	}
	sec, err := client.CoreV1().Secrets("builds").Get(ctx, created.Name+"-creds", metav1.GetOptions{})
	if err != nil || len(sec.OwnerReferences) != 1 {
		t.Fatalf("secret owner not set: %v", err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/builds", nil))
	var list []Build
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 1 || list[0].Request == nil || list[0].Request.Credentials.Password != "********" {
		t.Fatalf("list = %s", rec.Body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/builds/"+created.ID, nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "kubernetes_series") {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("DELETE", "/api/builds/"+created.ID, nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/builds/"+created.ID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete: %d", rec.Code)
	}
}

func TestAPIValidationAndCSRF(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.routes()

	req := httptest.NewRequest("POST", "/api/builds", strings.NewReader(`{"os":"nope"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"os"`) {
		t.Fatalf("validation: %d %s", rec.Code, rec.Body)
	}

	req = httptest.NewRequest("POST", "/api/builds", strings.NewReader(`os=ubuntu-2204`))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("form post should be rejected: %d", rec.Code)
	}

	req = httptest.NewRequest("DELETE", "/api/builds/deadbeef", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin delete should be rejected: %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/builds/../../etc", nil))
	if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "root:") {
		t.Fatal("path traversal")
	}
}

func TestStaticAssetsServed(t *testing.T) {
	s, _ := newTestServer(t)
	for _, p := range []string{"/", "/app.js", "/style.css"} {
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 200 {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
}

func TestContainerdPairing(t *testing.T) {
	cfg := testConfig()
	cfg.Catalog.OperatingSystems = append(cfg.Catalog.OperatingSystems, OSOption{ID: "ubuntu-2604"})
	vars := func(r BuildRequest) map[string]string {
		t.Helper()
		if r.OS == "" {
			r.OS = "rockylinux-9"
		}
		if err := r.normalize(cfg); err != nil {
			t.Fatal(err)
		}
		return r.packerVars(cfg)
	}
	const (
		fips216  = "8cf89db611b2a09a3829a054dab0155f04cec32880eb0344825fafa1ed6863e6"
		rocky216 = "https://packages.d2iq.com/dkp/containerd/containerd-2.1.6-d2iq.1-rocky-9.8-x86_64.tar.gz"
		rockySum = "540f5fc696649481e3634c8fbd7b3016560118530afede34f720576e90e99114"
		ubuntu22 = "https://packages.d2iq.com/dkp/containerd/containerd-2.1.6-d2iq.1-ubuntu-22.04-x86_64.tar.gz"
		ubuSum   = "89e18f2f188f7ae8a4432f3cd5ea76aec2689fd02e60f93338eee14a3a164872"
		rhel231  = "https://packages.d2iq.com/dkp/containerd/containerd-2.3.1-d2iq.1-rhel-9.8-x86_64.tar.gz"
		rhelSum  = "03ff4589cee96342fba90fc1fae49c5d87ba3d5e7ea231ca32844573386e3cf6"
	)
	for name, tc := range map[string]struct {
		req                 BuildRequest
		containerd, runc    string // "" = not passed, so the Packer default
		fipsVersion, fipsSH string
		bundle, bundleSHA   string
	}{
		"1.35 rocky":       {BuildRequest{KubernetesVersion: "v1.35.2"}, "2.1.6", "1.3.4", "", "", rocky216, rockySum},
		"1.35 ubuntu":      {BuildRequest{OS: "ubuntu-2204", KubernetesVersion: "v1.35.2"}, "2.1.6", "1.3.4", "", "", ubuntu22, ubuSum},
		"1.35 no bundle":   {BuildRequest{OS: "ubuntu-2604", KubernetesVersion: "v1.35.2"}, "2.1.6", "1.3.4", "", "", "", ""},
		"1.36 rhel":        {BuildRequest{OS: "rhel-9", SourceImage: "rhel-9.6", KubernetesVersion: "v1.36.2"}, "2.3.1", "1.4.2", "", "", rhel231, rhelSum},
		"1.36 no bundle":   {BuildRequest{OS: "ubuntu-2604", KubernetesVersion: "v1.36.2"}, "2.3.1", "1.4.2", "", "", "", ""},
		"unpaired minor":   {BuildRequest{KubernetesVersion: "v1.34.2"}, "", "", "", "", "", ""},
		"pinned":           {BuildRequest{KubernetesVersion: "v1.35.2", ExtraVars: map[string]string{"containerd_version": "2.3.1"}}, "2.3.1", "", "", "", "", ""},
		"pinned runc only": {BuildRequest{KubernetesVersion: "v1.35.2", ExtraVars: map[string]string{"runc_version": "1.3.5"}}, "2.1.6", "1.3.5", "", "", rocky216, rockySum},
		"own bundle":       {BuildRequest{KubernetesVersion: "v1.35.2", ExtraVars: map[string]string{"containerd_bundle_url": "https://mirror/c.tar.gz"}}, "2.1.6", "1.3.4", "", "", "https://mirror/c.tar.gz", ""},
		"fips 1.35":        {BuildRequest{KubernetesVersion: "v1.35.2", FIPS: true}, "2.1.6", "1.3.4", "2.1.6", fips216, "", ""},
	} {
		v := vars(tc.req)
		for k, want := range map[string]string{
			"containerd_version": tc.containerd, "runc_version": tc.runc,
			"fips_containerd_version": tc.fipsVersion, "fips_containerd_sha256": tc.fipsSH,
			"containerd_bundle_url": tc.bundle, "containerd_bundle_sha256": tc.bundleSHA,
		} {
			if got, set := v[k]; got != want || set != (want != "") {
				t.Errorf("%s: %s = %q (set %v), want %q", name, k, got, set, want)
			}
		}
	}

	// The chart's own FIPS bundle wins over the pair.
	cfg.FIPS.ContainerdVersion = "2.3.1"
	v := vars(BuildRequest{KubernetesVersion: "v1.35.2", FIPS: true})
	if _, set := v["fips_containerd_sha256"]; v["fips_containerd_version"] != "2.3.1" || set {
		t.Errorf("chart FIPS containerd: %v", v)
	}

	// Configured pairs replace the built-in one for their minor only.
	own := &Config{Containerd: map[string]ContainerdRelease{"v1.35": {Containerd: "2.1.7", Runc: "1.3.5"}}}
	own.applyDefaults()
	if own.Containerd["v1.35"].Containerd != "2.1.7" || own.Containerd["v1.36"].Containerd != "2.3.1" {
		t.Errorf("merged pairs = %+v", own.Containerd)
	}
	if got := (ContainerdBundle{URL: "https://mirror/x.tar.gz"}).BundleURL("2.1.6"); got != "https://mirror/x.tar.gz" {
		t.Errorf("mirror bundle URL = %q", got)
	}
}

func TestLoadConfigValidatesContainerd(t *testing.T) {
	for name, body := range map[string]string{
		"key":           `{"containerd":{"1.35":{"containerd":"2.1.6","runc":"1.3.4"}}}`,
		"runc":          `{"containerd":{"v1.35":{"containerd":"2.1.6"}}}`,
		"sha256":        `{"containerd":{"v1.35":{"containerd":"2.1.6","runc":"1.3.4","fipsSha256":"abc"}}}`,
		"bundle distro": `{"containerd":{"v1.35":{"containerd":"2.1.6","runc":"1.3.4","bundles":{"rockylinux-9":{"distro":"rocky","sha256":"` + strings.Repeat("a", 64) + `"}}}}}`,
		"bundle url":    `{"containerd":{"v1.35":{"containerd":"2.1.6","runc":"1.3.4","bundles":{"rockylinux-9":{"url":"file:///x","sha256":"` + strings.Repeat("a", 64) + `"}}}}}`,
		"bundle sha":    `{"containerd":{"v1.35":{"containerd":"2.1.6","runc":"1.3.4","bundles":{"rockylinux-9":{"distro":"rocky-9.8"}}}}}`,
	} {
		path := t.TempDir() + "/config.json"
		cfg := `{"builder":{"image":"x"},"nutanix":{"credentialsSecret":"s"},"catalog":{"operatingSystems":[{"id":"ubuntu-2204"}]},` + body[1:]
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "containerd") {
			t.Errorf("%s: want a containerd error, got %v", name, err)
		}
	}
}
