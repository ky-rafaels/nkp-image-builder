package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	labelManagedBy  = "app.kubernetes.io/managed-by"
	managedByValue  = "nkp-image-builder-webui"
	labelBuildID    = "image-builder.nutanix.com/build-id"
	labelOS         = "image-builder.nutanix.com/os"
	annotationReq   = "image-builder.nutanix.com/request"
	annotationImage = "image-builder.nutanix.com/image-name"
	varsFileKey     = "overrides.json"
	varsMountPath   = "/etc/image-builder"
)

// BuildRequest is what the UI submits. Secret fields are never persisted
// anywhere except the per-build Secret, and are stripped before the request is
// stored as an annotation on the Job.
type BuildRequest struct {
	OS                string `json:"os"`
	KubernetesVersion string `json:"kubernetesVersion"`
	ImageName         string `json:"imageName"`
	ClusterName       string `json:"clusterName"`
	SubnetName        string `json:"subnetName"`
	CPUs              int    `json:"cpus"`
	MemoryMB          int    `json:"memoryMB"`
	DiskSizeGB        int    `json:"diskSizeGB"`
	SourceImageURL    string `json:"sourceImageURL,omitempty"`
	// SourceImage references an image already in Prism Central, by name or
	// UUID, to boot the build VM from instead of downloading SourceImageURL.
	SourceImage string            `json:"sourceImage,omitempty"`
	HTTPProxy   string            `json:"httpProxy,omitempty"`
	HTTPSProxy  string            `json:"httpsProxy,omitempty"`
	NoProxy     string            `json:"noProxy,omitempty"`
	ExtraDebs   string            `json:"extraDebs,omitempty"`
	ExtraRPMs   string            `json:"extraRpms,omitempty"`
	ExtraVars   map[string]string `json:"extraVars,omitempty"`
	// FIPS builds a FIPS 140 image: FIPS kernel mode and crypto policy plus
	// FIPS builds of Kubernetes, containerd and runc.
	FIPS bool `json:"fips,omitempty"`
	// STIG hardens the image to the DISA STIG. Implies FIPS.
	STIG bool `json:"stig,omitempty"`
	// GPU attaches a GPU from the build cluster to the build VM and installs
	// the NVIDIA driver for it.
	GPU *GPURequest `json:"gpu,omitempty"`
	// Airgap builds from the artifact store alone (airgap.go): the build VM
	// downloads nothing and boots from SourceImage.
	Airgap bool `json:"airgap,omitempty"`
	// OSPackageBundles are the artifact store's OS package bundles an
	// air-gapped build installs from. Empty picks the bundle named for the
	// build's Kubernetes version, OS and options.
	OSPackageBundles []string `json:"osPackageBundles,omitempty"`
	// HarvestPackages makes an online build save the packages it installs to
	// the artifact store, as the OS package bundle for air-gapped builds of
	// the same OS, base image and options.
	HarvestPackages bool `json:"harvestPackages,omitempty"`
	// airgapFiles are the artifacts an air-gapped build's pod downloads
	// (airgapPreflight).
	airgapFiles []Artifact

	// Optional per-build credentials.
	Credentials *BuildCredentials `json:"credentials,omitempty"`
}

const (
	gpuModePassthrough = "passthrough"
	gpuModeVGPU        = "vgpu"
)

type GPURequest struct {
	// Name as Prism Central lists it on the cluster's hosts: a GPU model
	// for passthrough (e.g. "NVIDIA L40S") or a vGPU profile.
	Name string `json:"name"`
	// Mode is "passthrough" (NVIDIA data center driver) or "vgpu" (NVIDIA
	// vGPU guest driver). Defaults to passthrough.
	Mode string `json:"mode,omitempty"`
}

// imageNameSuffix is the {gpu} part of default image names.
func (g *GPURequest) imageNameSuffix() string {
	switch {
	case g == nil:
		return ""
	case g.Mode == gpuModeVGPU:
		return "-vgpu"
	default:
		return "-gpu"
	}
}

type BuildCredentials struct {
	Endpoint string `json:"endpoint,omitempty"`
	Port     string `json:"port,omitempty"`
	Insecure *bool  `json:"insecure,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	RHSMUser string `json:"rhsmUser,omitempty"`
	RHSMPass string `json:"rhsmPass,omitempty"`
}

func (c *BuildCredentials) empty() bool {
	return c == nil || (c.Endpoint == "" && c.Port == "" && c.Insecure == nil &&
		c.Username == "" && c.Password == "" && c.RHSMUser == "" && c.RHSMPass == "")
}

var (
	reK8sVersion = regexp.MustCompile(`^v1\.(\d+)\.(\d+)$`)
	// Prism image names are fairly permissive, but this value is also used in
	// a VM name and passed through make/packer, so keep it conservative.
	reImageName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)
	reNutanixRef = regexp.MustCompile(`^[^\x00-\x1f"'\\` + "`" + `$]{1,128}$`)
	rePackages   = regexp.MustCompile(`^[A-Za-z0-9._+:=~ -]*$`)
	reVarName    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	reProxy      = regexp.MustCompile(`^[^\s"'\\` + "`" + `$]*$`)
	rePort       = regexp.MustCompile(`^[0-9]{1,5}$`)
	reUUID       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	reHost       = regexp.MustCompile(`^[A-Za-z0-9.:\-\[\]]{1,253}$`)
)

// Variables the UI controls itself, or that would let a user subvert the
// build (credentials, the build VM's SSH user, arbitrary post-processor
// commands, ansible role injection). Extra vars may not set these.
var deniedExtraVars = map[string]bool{
	"nutanix_endpoint": true, "nutanix_port": true, "nutanix_insecure": true,
	"nutanix_username": true, "nutanix_password": true,
	"nutanix_cluster_name": true, "nutanix_subnet_name": true,
	"nutanix_port_env": true, "nutanix_insecure_env": true,
	"ssh_username": true, "ssh_password": true, "encrypted_ssh_password": true,
	"ssh_private_key_file": true, "ssh_public_key": true,
	"user_data": true, "image_name": true, "build_name": true,
	"custom_post_processor": true, "custom_post_processor_command": true,
	"ansible_extra_vars": true, "ansible_common_vars": true, "ansible_user_vars": true,
	"custom_role_names": true, "node_custom_roles_pre": true, "node_custom_roles_post": true,
	"node_custom_roles_post_sysprep": true, "firstboot_custom_roles_pre": true,
	"firstboot_custom_roles_post": true, "pip_conf_file": true,
	"kubernetes_semver": true, "kubernetes_series": true,
	"kubernetes_deb_version": true, "kubernetes_rpm_version": true,
	"cpus": true, "memory": true, "disk_size_gb": true, "image_url": true,
	"source_image_name": true, "source_image_uuid": true,
	// Would delete the source image from Prism Central after the build --
	// destructive when the source is a shared, pre-existing image.
	"source_image_delete": true,
	// FIPS is a form option and its sources are set by the administrator in
	// the chart (fips.*), so users can't swap in non-FIPS packages. (In FIPS
	// mode the template ignores containerd_version/kubernetes_container_registry
	// in favour of the fips_* sources.)
	"fips_enabled": true,
	// The GPU is a form option and its driver sources are set in the chart
	// (gpu.nvidia.*).
	"nutanix_gpu_name": true,
	// Tools from the builder image that air-gapped builds rely on.
	"vm_tools_dir": true,
}

// deniedExtraVarPrefixes extends deniedExtraVars to whole families. Air-gapped
// builds are a form option too, and their artifacts come from the store.
var deniedExtraVarPrefixes = []string{"fips_", "stig_", "gpu_", "airgap_"}

// buildWrapper runs `make <target>` in its own process group and turns the
// pod's SIGTERM (cancel / delete) into a SIGINT for the whole group -- the same
// thing Ctrl-C does -- so Packer tears down the build VM in Prism Central
// instead of being killed outright. Running make directly as PID 1 would
// leave the signal unhandled and orphan the VM.
const buildWrapper = `set -m
make "$@" &
pid=$!
set +m
trap 'echo "[webui] cancellation requested: interrupting packer so it can clean up the build VM"; kill -INT -- -"$pid" 2>/dev/null' TERM INT
while :; do
  wait "$pid"; rc=$?
  kill -0 "$pid" 2>/dev/null || exit "$rc"
done`

type fieldErrors map[string]string

func (f fieldErrors) Error() string {
	keys := make([]string, 0, len(f))
	for k := range f {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+f[k])
	}
	return strings.Join(parts, "; ")
}

const defaultImageNameTemplate = "{prefix}{os}{fips}{stig}{gpu}-release-{version}-{timestamp}.qcow2"

// Smallest build disk for a DISA STIG image: the cloud image's ~10 GB root
// plus the stig_partition_sizes volumes and at least 10 GB for /var.
const minSTIGDiskSizeGB = 40

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// reYearMonthOS turns "ubuntu-2404" into "ubuntu-24.04" for image names.
var reYearMonthOS = regexp.MustCompile(`^(.+-)(\d{2})(\d{2})$`)

// now is replaced in tests.
var now = time.Now

func defaultImageName(d BuildDefaults, o OSOption, k8sVersion string, fips, stig bool, gpu string, t time.Time) string {
	tmpl := d.ImageNameTemplate
	if tmpl == "" {
		tmpl = defaultImageNameTemplate
	}
	osName := o.ImageNameOS
	if osName == "" {
		osName = reYearMonthOS.ReplaceAllString(o.ID, "$1$2.$3")
	}
	return strings.NewReplacer(
		"{prefix}", d.ImageNamePrefix,
		"{os}", osName,
		"{version}", strings.TrimPrefix(k8sVersion, "v"),
		"{timestamp}", t.UTC().Format("20060102150405"),
		"{fips}", map[bool]string{true: "-fips"}[fips],
		"{stig}", map[bool]string{true: "-stig"}[stig],
		"{gpu}", gpu,
	).Replace(tmpl)
}

// normalize fills defaults and validates. It returns fieldErrors so the UI
// can highlight individual inputs.
func (r *BuildRequest) normalize(cfg *Config) error {
	errs := fieldErrors{}
	d := cfg.Defaults
	trim := func(s *string) { *s = strings.TrimSpace(*s) }
	for _, s := range []*string{&r.OS, &r.KubernetesVersion, &r.ImageName, &r.ClusterName,
		&r.SubnetName, &r.SourceImageURL, &r.SourceImage, &r.HTTPProxy, &r.HTTPSProxy, &r.NoProxy,
		&r.ExtraDebs, &r.ExtraRPMs} {
		trim(s)
	}
	for i := range r.OSPackageBundles {
		trim(&r.OSPackageBundles[i])
	}
	if r.KubernetesVersion == "" {
		r.KubernetesVersion = d.KubernetesVersion
	}
	if r.ClusterName == "" {
		r.ClusterName = d.ClusterName
	}
	if r.SubnetName == "" {
		r.SubnetName = d.SubnetName
	}
	if r.DiskSizeGB == 0 {
		r.DiskSizeGB = d.DiskSizeGB
	}
	if r.HTTPProxy == "" {
		r.HTTPProxy = d.HTTPProxy
	}
	if r.HTTPSProxy == "" {
		r.HTTPSProxy = d.HTTPSProxy
	}
	if r.NoProxy == "" {
		r.NoProxy = d.NoProxy
	}

	osOpt, ok := cfg.osByID(r.OS)
	if r.STIG {
		// FIPS mode is a STIG requirement (V-258230, CAT I).
		r.FIPS = true
		switch {
		case !cfg.STIG.Enabled:
			errs["stig"] = "DISA STIG builds are not enabled on this service"
		case ok && !osOpt.STIGCapable:
			errs["stig"] = osOpt.Label + " does not support DISA STIG builds here; use RHEL 9 or Rocky Linux 9"
		}
	}
	if !ok {
		errs["os"] = "unsupported operating system"
	}
	if g := r.GPU; g != nil {
		g.Name = strings.TrimSpace(g.Name)
		g.Mode = strings.ToLower(strings.TrimSpace(g.Mode))
		if g.Mode == "" {
			g.Mode = gpuModePassthrough
		}
		if g.Name == "" {
			r.GPU = nil
		}
	}
	// Once STIG and the GPU are settled: those builds get a bigger build VM.
	size := d.vmSize(r.STIG || r.GPU != nil)
	if r.CPUs == 0 {
		r.CPUs = size.CPUs
	}
	if r.MemoryMB == 0 {
		r.MemoryMB = size.MemoryMB
	}
	if g := r.GPU; g != nil {
		n := cfg.GPU.NVIDIA
		switch {
		case !cfg.GPU.Enabled:
			errs["gpu"] = "GPU builds are not enabled on this service"
		case ok && !osOpt.GPUCapable:
			errs["gpu"] = osOpt.Label + " does not support GPU builds here; use Ubuntu, RHEL 9 or Rocky Linux 9"
		case !reNutanixRef.MatchString(g.Name):
			errs["gpu"] = "invalid GPU name"
		case g.Mode != gpuModePassthrough && g.Mode != gpuModeVGPU:
			errs["gpu"] = `type must be "passthrough" or "vgpu"`
		case g.Mode == gpuModeVGPU && r.STIG && n.VGPUDriver.RPM.URL == "":
			errs["gpu"] = "DISA STIG builds with a vGPU need the vGPU guest driver as an .rpm (gpu.nvidia.vgpuDriver.rpm), which isn't configured; fapolicyd only trusts packaged files"
		case g.Mode == gpuModeVGPU:
			if _, ok := n.vgpuDriverFor(r.OS, r.STIG); !ok {
				errs["gpu"] = "vGPU profiles need the NVIDIA vGPU guest driver, which isn't configured on this service for this OS (gpu.nvidia.vgpuDriver); pick a passthrough GPU"
			}
		}
	}
	if !reK8sVersion.MatchString(r.KubernetesVersion) {
		errs["kubernetesVersion"] = "must look like v1.36.1"
	}
	if r.ImageName == "" && ok && reK8sVersion.MatchString(r.KubernetesVersion) {
		r.ImageName = defaultImageName(d, osOpt, r.KubernetesVersion, r.FIPS, r.STIG, r.GPU.imageNameSuffix(), now())
	}
	if !reImageName.MatchString(r.ImageName) {
		errs["imageName"] = "1-80 chars: letters, digits, '.', '_' or '-'"
	}
	if !reNutanixRef.MatchString(r.ClusterName) {
		errs["clusterName"] = "required"
	}
	if !reNutanixRef.MatchString(r.SubnetName) {
		errs["subnetName"] = "required"
	}
	if r.CPUs < 1 || r.CPUs > 64 {
		errs["cpus"] = "must be between 1 and 64"
	}
	if r.MemoryMB < 1024 || r.MemoryMB > 262144 {
		errs["memoryMB"] = "must be between 1024 and 262144"
	}
	if r.DiskSizeGB < 10 || r.DiskSizeGB > 2048 {
		errs["diskSizeGB"] = "must be between 10 and 2048"
	} else if r.STIG && r.DiskSizeGB < minSTIGDiskSizeGB {
		// The ~10 GB image plus separate /var, /var/log, /var/log/audit,
		// /var/tmp, /home and /tmp volumes (packer/files/stig/stig-partitions.sh).
		errs["diskSizeGB"] = fmt.Sprintf("DISA STIG builds need at least %d GB for the separate STIG filesystems", minSTIGDiskSizeGB)
	}
	if r.SourceImageURL != "" {
		u, err := url.Parse(r.SourceImageURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
			!reProxy.MatchString(r.SourceImageURL) {
			errs["sourceImageURL"] = "must be an http(s) URL"
		}
	}
	if r.SourceImage != "" {
		if r.SourceImageURL != "" {
			errs["sourceImage"] = "choose either a URL or an existing Prism Central image, not both"
		} else if !reNutanixRef.MatchString(r.SourceImage) {
			errs["sourceImage"] = "invalid image name"
		}
	}
	if r.FIPS {
		switch {
		case !cfg.FIPS.Enabled:
			errs["fips"] = "FIPS builds are not enabled on this service"
		case ok && !osOpt.FIPSCapable:
			errs["fips"] = osOpt.Label + " does not support FIPS builds here; use RHEL 9 or Rocky Linux 9"
		}
	}
	if r.SourceImageURL == "" && r.SourceImage == "" && ok && osOpt.RequiresImageURL {
		errs["sourceImage"] = osOpt.Label + " has no default source image: give a URL or an existing Prism Central image"
	}
	for name, v := range map[string]string{"httpProxy": r.HTTPProxy, "httpsProxy": r.HTTPSProxy, "noProxy": r.NoProxy} {
		if len(v) > 1024 || !reProxy.MatchString(v) {
			errs[name] = "contains invalid characters"
		}
	}
	if len(r.ExtraDebs) > 2048 || !rePackages.MatchString(r.ExtraDebs) {
		errs["extraDebs"] = "space-separated package names only"
	}
	if len(r.ExtraRPMs) > 2048 || !rePackages.MatchString(r.ExtraRPMs) {
		errs["extraRpms"] = "space-separated package names only"
	}
	if len(r.ExtraVars) > 0 {
		if !cfg.Features.AllowExtraVars {
			errs["extraVars"] = "extra Packer variables are disabled on this server"
		} else {
			for k, v := range r.ExtraVars {
				switch {
				case !reVarName.MatchString(k):
					errs["extraVars"] = fmt.Sprintf("invalid variable name %q", k)
				case deniedExtraVars[k] || hasAnyPrefix(k, deniedExtraVarPrefixes):
					errs["extraVars"] = fmt.Sprintf("%q is managed by the form and cannot be overridden", k)
				case len(v) > 4096 || strings.ContainsAny(v, "\x00\n\r"):
					errs["extraVars"] = fmt.Sprintf("value for %q is invalid", k)
				}
			}
		}
	}

	r.validateAirgap(cfg, osOpt, ok, errs)

	c := r.Credentials
	if !c.empty() {
		if !cfg.Features.AllowCredentialOverride {
			errs["credentials"] = "per-build credentials are disabled on this server"
		} else {
			trim(&c.Endpoint)
			trim(&c.Port)
			trim(&c.Username)
			trim(&c.RHSMUser)
			if c.Endpoint != "" && !reHost.MatchString(c.Endpoint) {
				errs["credentials.endpoint"] = "hostname or IP only (no scheme)"
			}
			if c.Port != "" && !rePort.MatchString(c.Port) {
				errs["credentials.port"] = "must be a port number"
			}
			if (c.Username == "") != (c.Password == "") {
				errs["credentials.password"] = "username and password must be provided together"
			}
			if (c.RHSMUser == "") != (c.RHSMPass == "") {
				errs["credentials.rhsmPass"] = "RHSM username and password must be provided together"
			}
		}
	}

	if len(errs) > 0 {
		return errs
	}
	return nil
}

// packerVars renders the var-file handed to the build via PACKER_VAR_FILES.
// The Makefile places PACKER_VAR_FILES last on the packer command line, so
// these values win over packer/config/*.json and packer/nutanix/<os>.json.
func (r *BuildRequest) packerVars(cfg *Config) map[string]string {
	m := reK8sVersion.FindStringSubmatch(r.KubernetesVersion)
	minor := m[1]
	plain := strings.TrimPrefix(r.KubernetesVersion, "v")

	vars := map[string]string{}
	if o, ok := cfg.osByID(r.OS); ok {
		for k, v := range o.PackerVars {
			vars[k] = v
		}
	}
	for k, v := range r.ExtraVars {
		vars[k] = v
	}
	set := func(k, v string) {
		if v != "" {
			vars[k] = v
		}
	}
	set("kubernetes_semver", r.KubernetesVersion)
	set("kubernetes_series", "v1."+minor)
	// No package revision: pkgs.k8s.io sometimes republishes a release under
	// a new one (1.36.2-2.1), so the build installs the newest it has.
	set("kubernetes_deb_version", plain)
	set("kubernetes_rpm_version", plain)
	// crictl is versioned in lock-step with Kubernetes minors; only default
	// it when the user hasn't pinned one via extra vars.
	if _, pinned := r.ExtraVars["crictl_version"]; !pinned {
		set("crictl_version", "1."+minor+".0")
	}
	// containerd and runc follow the Kubernetes minor, as in NKP's own node
	// images, and come from NKP's bundle for the OS when there is one.
	// Pinning containerd_version via extra vars opts out of all of it.
	rel, paired := cfg.Containerd["v1."+minor]
	if _, pinned := r.ExtraVars["containerd_version"]; paired && !pinned {
		set("containerd_version", rel.Containerd)
		if _, pinned := r.ExtraVars["runc_version"]; !pinned {
			set("runc_version", rel.Runc)
		}
		_, ownBundle := r.ExtraVars["containerd_bundle_url"]
		if b, ok := rel.Bundles[r.OS]; ok && !r.FIPS && !ownBundle {
			set("containerd_bundle_url", b.BundleURL(rel.Containerd))
			set("containerd_bundle_sha256", b.SHA256)
		}
	}
	set("image_name", r.ImageName)
	set("nutanix_cluster_name", r.ClusterName)
	set("nutanix_subnet_name", r.SubnetName)
	set("cpus", fmt.Sprint(r.CPUs))
	set("memory", fmt.Sprint(r.MemoryMB))
	set("disk_size_gb", fmt.Sprint(r.DiskSizeGB))
	set("image_url", r.SourceImageURL)
	if reUUID.MatchString(r.SourceImage) {
		set("source_image_uuid", strings.ToLower(r.SourceImage))
	} else {
		set("source_image_name", r.SourceImage)
	}
	set("http_proxy", r.HTTPProxy)
	set("https_proxy", r.HTTPSProxy)
	set("no_proxy", r.NoProxy)
	set("extra_debs", r.ExtraDebs)
	set("extra_rpms", r.ExtraRPMs)
	if r.FIPS {
		for k, v := range cfg.FIPS.packerVars(r.KubernetesVersion) {
			vars[k] = v
		}
		// The BoringCrypto bundle for the minor's containerd, unless the chart
		// names its own (fips.containerdVersion / fips.containerdURL).
		if paired && rel.FIPSSHA256 != "" && cfg.FIPS.ContainerdVersion == "" && cfg.FIPS.ContainerdURL == "" {
			vars["fips_containerd_version"] = rel.Containerd
			vars["fips_containerd_sha256"] = rel.FIPSSHA256
		}
		vars["fips_enabled"] = "true"
	}
	if r.STIG {
		vars["stig_enabled"] = "true"
		if len(cfg.STIG.ExtraExceptions) > 0 {
			b, _ := json.Marshal(cfg.STIG.ExtraExceptions)
			vars["stig_extra_exceptions"] = string(b)
		}
		if cfg.STIG.RemoteSyslog != "" {
			vars["stig_remote_syslog"] = cfg.STIG.RemoteSyslog
		}
		if cfg.STIG.GrubSuperuser != "" {
			vars["stig_grub_superuser"] = cfg.STIG.GrubSuperuser
		}
		if len(cfg.STIG.NTPServers) > 0 {
			vars["stig_ntp_servers"] = strings.Join(cfg.STIG.NTPServers, ",")
		}
		if len(cfg.STIG.DNSServers) > 0 {
			vars["stig_dns_servers"] = strings.Join(cfg.STIG.DNSServers, ",")
		}
		if g := cfg.STIG.SudoAdminGroup; g != nil {
			vars["stig_sudo_admin_group"] = *g
		}
		if len(cfg.STIG.ExtraAuthorizedLocalUsers) > 0 {
			b, _ := json.Marshal(cfg.STIG.ExtraAuthorizedLocalUsers)
			vars["stig_extra_authorized_local_users"] = string(b)
		}
	}
	if g := r.GPU; g != nil {
		vars["nutanix_gpu_name"] = g.Name
		var vgpu *VGPUDriver
		if d, ok := cfg.GPU.NVIDIA.vgpuDriverFor(r.OS, r.STIG); ok && g.Mode == gpuModeVGPU {
			vgpu = &d
		}
		for k, v := range cfg.GPU.NVIDIA.packerVars(vgpu) {
			vars[k] = v
		}
	}
	r.airgapPackerVars(cfg, vars)
	return vars
}

// redacted returns a copy safe to store on the Job and show in the UI.
func (r BuildRequest) redacted() BuildRequest {
	if !r.Credentials.empty() {
		c := *r.Credentials
		if c.Password != "" {
			c.Password = "********"
		}
		if c.RHSMPass != "" {
			c.RHSMPass = "********"
		}
		r.Credentials = &c
	} else {
		r.Credentials = nil
	}
	return r
}

func (r *BuildRequest) credentialEnv() map[string]string {
	env := map[string]string{}
	c := r.Credentials
	if c.empty() {
		return env
	}
	add := func(k, v string) {
		if v != "" {
			env[k] = v
		}
	}
	add("NUTANIX_ENDPOINT", c.Endpoint)
	add("NUTANIX_PORT", c.Port)
	if c.Insecure != nil {
		env["NUTANIX_INSECURE"] = fmt.Sprint(*c.Insecure)
	}
	add("NUTANIX_USERNAME", c.Username)
	add("NUTANIX_PASSWORD", c.Password)
	add("RHSM_USER", c.RHSMUser)
	add("RHSM_PASS", c.RHSMPass)
	return env
}

func newBuildID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// buildObjects assembles the ConfigMap, optional Secret and Job for a build.
// Owner references from the ConfigMap/Secret to the Job are added after the
// Job is created (its UID isn't known yet), so the dependents are garbage
// collected together with the Job.
func buildObjects(cfg *Config, req *BuildRequest, id string) (*corev1.ConfigMap, *corev1.Secret, *batchv1.Job, error) {
	name := "nkp-ib-" + id
	labels := map[string]string{
		labelManagedBy: managedByValue,
		labelBuildID:   id,
		labelOS:        req.OS,
	}

	varsJSON, err := json.MarshalIndent(req.packerVars(cfg), "", "  ")
	if err != nil {
		return nil, nil, nil, err
	}
	reqJSON, err := json.Marshal(req.redacted())
	if err != nil {
		return nil, nil, nil, err
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cfg.Namespace, Labels: labels},
		Data:       map[string]string{varsFileKey: string(varsJSON)},
	}

	envFrom := []corev1.EnvFromSource{{
		SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: cfg.Nutanix.CredentialsSecret},
		},
	}}

	var secret *corev1.Secret
	if credEnv := req.credentialEnv(); len(credEnv) > 0 {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-creds", Namespace: cfg.Namespace, Labels: labels},
			Type:       corev1.SecretTypeOpaque,
			StringData: credEnv,
		}
		// Later envFrom sources win, so per-build values override the defaults.
		envFrom = append(envFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: secret.Name},
			},
		})
	}

	env := []corev1.EnvVar{
		{Name: "PACKER_VAR_FILES", Value: varsMountPath + "/" + varsFileKey},
		{Name: "PACKER_COLOR", Value: "false"},
		{Name: "PACKER_NO_COLOR", Value: "1"},
		{Name: "ANSIBLE_NOCOLOR", Value: "1"},
		{Name: "ANSIBLE_FORCE_COLOR", Value: "0"},
		{Name: "CHECKPOINT_DISABLE", Value: "1"},
		// Timestamps every line of Packer's output, so the log shows how long
		// each phase took (the Makefile appends its own flags to this).
		{Name: "PACKER_FLAGS", Value: "-timestamp-ui"},
	}
	env = append(env, cfg.Builder.ExtraEnv...)

	var pullSecrets []corev1.LocalObjectReference
	for _, s := range cfg.Builder.ImagePullSecrets {
		pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: s})
	}

	backoff := int32(0)     // a failed packer build should not silently retry
	automountToken := false // builds never talk to the Kubernetes API

	podSpec := corev1.PodSpec{
		RestartPolicy:                 corev1.RestartPolicyNever,
		ServiceAccountName:            cfg.Builder.ServiceAccountName,
		AutomountServiceAccountToken:  &automountToken,
		ImagePullSecrets:              pullSecrets,
		NodeSelector:                  cfg.Builder.NodeSelector,
		Tolerations:                   cfg.Builder.Tolerations,
		TerminationGracePeriodSeconds: cfg.Builder.TerminationGracePeriodSeconds,
		SecurityContext:               cfg.Builder.PodSecurityContext,
		Containers: []corev1.Container{{
			Name:            buildContainer,
			Image:           cfg.Builder.Image,
			ImagePullPolicy: cfg.Builder.ImagePullPolicy,
			Command:         []string{"/bin/bash", "-c", buildWrapper, "build-wrapper"},
			Args:            []string{"build-nutanix-" + req.OS},
			Env:             env,
			EnvFrom:         envFrom,
			Resources:       cfg.Builder.Resources,
			SecurityContext: cfg.Builder.SecurityContext,
			VolumeMounts: []corev1.VolumeMount{{
				Name: "build-vars", MountPath: varsMountPath, ReadOnly: true,
			}},
		}},
		Volumes: []corev1.Volume{{
			Name: "build-vars",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: cm.Name},
				},
			},
		}},
	}
	airgapPod(cfg, req, &podSpec)

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: cfg.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				annotationReq:   string(reqJSON),
				annotationImage: req.ImageName,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoff,
			TTLSecondsAfterFinished: cfg.Builder.TTLSecondsAfterFinished,
			ActiveDeadlineSeconds:   cfg.Builder.ActiveDeadlineSeconds,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       podSpec,
			},
		},
	}
	return cm, secret, job, nil
}
