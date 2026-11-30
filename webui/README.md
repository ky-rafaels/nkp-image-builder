# NKP Image Builder web UI

A small web service, deployed with Helm, that lets users fill out a form and
build a Kubernetes node image on Nutanix AHV using this repository's
`images/capi` Packer + Ansible pipeline. The finished image is registered in
Prism Central, ready for use with Nutanix Kubernetes Platform (NKP).

```
 browser ──► webui (Deployment) ──creates──► Job: nkp-ib-<id>
                                              │  image: images/capi/Dockerfile
                                              │  cmd:   make build-nutanix-<os>
                                              │  env:   NUTANIX_* from Secret
                                              │  vars:  ConfigMap → PACKER_VAR_FILES
                                              ▼
                                   Prism Central API ── build VM on AHV
                                              │  (SSH from pod → ansible + goss)
                                              ▼
                                   image "nkp-<os>-release-<version>-<ts>.qcow2" in PC
```

* **No state of its own.** Each build is a Kubernetes Job. Its form inputs (with
  secrets removed) are stored as a Job annotation, and its logs are the pod's
  logs. Finished Jobs are cleaned up after `builder.ttlSecondsAfterFinished`.
* **Unmodified build pipeline.** The Job runs the same `make build-nutanix-<os>`
  target you would run by hand. The form is rendered into a Packer var-file that
  the Makefile appends last through `PACKER_VAR_FILES`, so form values override
  `packer/config/*.json` and `packer/nutanix/<os>.json`.
* **Cancelling cleans up.** Cancelling a build deletes the Job. The pod's
  SIGTERM is turned into a SIGINT for the whole `make`/`packer` process group
  (the same as Ctrl-C), and Packer gets `builder.terminationGracePeriodSeconds`
  to delete the build VM in Prism Central.

## What the form sets

| Form field | Packer variable(s) |
|---|---|
| Operating system | make target `build-nutanix-<id>` (`packer/nutanix/<id>.json`) |
| Kubernetes version `v1.X.Y` | `kubernetes_semver`, `kubernetes_series=v1.X`, `kubernetes_deb_version=1.X.Y` (the build installs the newest package revision, e.g. `1.36.2-2.1`), `kubernetes_rpm_version=1.X.Y`, `crictl_version=1.X.0`, and the containerd NKP ships with that minor: `containerd_version`/`runc_version` 2.1.6/1.3.4 for v1.35 and 2.3.1/1.4.2 for v1.36. Builds of Rocky 9, RHEL 9 and Ubuntu 22.04/24.04 install NKP's own bundle of that containerd (`containerd_bundle_url`/`containerd_bundle_sha256`), so nodes report e.g. `containerd://2.1.6-d2iq.1` or `containerd://2.3.1-d2iq.1`; FIPS builds get the matching `fips_containerd_version`/`fips_containerd_sha256`. Change the pairs with `containerd` in the chart values; an extra var `containerd_version` overrides them for one build |
| Image name | `image_name` (also the build VM name). Blank uses `defaults.imageNameTemplate`, by default `nkp-<os>[-fips][-stig][-gpu\|-vgpu]-release-<version>-<UTC timestamp>.qcow2`, e.g. `nkp-ubuntu-24.04-release-1.36.1-20261105143022.qcow2` |
| Cluster / subnet | `nutanix_cluster_name` / `nutanix_subnet_name` |
| vCPU / memory / disk | `cpus` / `memory` / `disk_size_gb`. STIG and GPU builds default to `defaults.largeBuild` (4 vCPU, 8192 MB) instead of `defaults.cpus`/`memoryMB`. |
| Source image: repo default | `image_url` from `packer/nutanix/<os>.json` (not offered for RHEL and Flatcar) |
| Source image: Prism Central image | `source_image_uuid` if the value is a UUID, otherwise `source_image_name`. The build boots from that existing image and never modifies or deletes it. |
| Source image: download URL | `image_url` |
| DISA STIG hardening (RHEL 9, Rocky 9) | `stig_enabled=true` (implies FIPS), `stig_extra_exceptions` and `stig_remote_syslog` from the chart. See [DISA STIG images](#disa-stig-images). |
| FIPS 140 mode (RHEL 9, Rocky 9) | `fips_enabled=true` plus the `fips.*` sources from the chart. See [FIPS images](#fips-images). |
| Attach a GPU (Ubuntu, RHEL 9, Rocky 9) | `nutanix_gpu_name`, plus the `gpu.nvidia.*` driver settings from the chart. See [GPU images](#gpu-images). |
| Proxies, extra packages | `http_proxy`, `https_proxy`, `no_proxy`, `extra_debs`, `extra_rpms` |
| Extra variables | any other variable in `packer/nutanix/variables.pkr.hcl` except credentials, SSH, naming and custom ansible/post-processor hooks. They override the OS's `packerVars` from the chart, e.g. `redhat_releasever` (see [OS updates and the kernel](#os-updates-and-the-kernel)) |
| Credential override | per-build Secret: `NUTANIX_ENDPOINT/PORT/INSECURE/USERNAME/PASSWORD`, `RHSM_USER/PASS` |
| Network: Online, save OS packages | `airgap_harvest_dir`, `airgap_harvest_upload_url` (the artifact store). See [Air-gapped builds](#air-gapped-builds). |
| Network: Air-gapped | `airgap_artifacts_dir` (the artifacts the build pod downloaded) and `airgap_os_package_bundles` |

The rendered var-file is shown in each build's detail view.

The form doesn't set the container runtime. Every image gets the same
containerd as NKP's own node images, whatever the Kubernetes version:
upstream containerd 2.3.1 and runc 1.4.2 (`packer/config/containerd.json`).
FIPS images get the FIPS 2.3.1 bundle instead (see [FIPS images](#fips-images)).
An extra `containerd_version` must be one the bundled `containerd.service`
supports (`containerd_service_template_versions` in the containerd role,
currently 2.3.1 and 2.3.2), or the build fails.

## OS updates and the kernel

Every RHEL, Rocky and Ubuntu build brings the source image up to date before
anything else (`ansible/os-update.yml`):

1. It upgrades every package, the kernel included, from the build's repos.
2. It reboots once (`packer/files/reboot-if-needed.sh`) when FIPS mode, a GPU
   or a new kernel needs it. FIPS and GPU builds always reboot, as before.
   The FIPS, STIG and GPU steps and goss then run on the kernel the image
   boots.
3. It removes every other kernel, including the source image's. The image
   carries only the patched kernel, so CVE scans don't report the old one.
   Set the Packer variable `remove_unbooted_kernels=false` to keep it.

By default the build installs the newest release in the repos. Rocky Linux's
own repos follow the newest 9.x: once Rocky 9.9 is out, a build from a 9.8
image becomes 9.9. To stay on a minor release, set these per OS in
`catalog.operatingSystems[].packerVars`, or per build as extra variables:

| Variable | Effect |
|---|---|
| `redhat_releasever` | Pins RHEL or Rocky Linux to a minor release, e.g. `9.8`. Rocky installs from that release on `rocky_repo_base_url` (`https://dl.rockylinux.org` or your mirror of it): from `pub/` while it's current, from `vault/` once it's superseded. **A superseded Rocky release gets no more fixes.** RHEL uses `subscription-manager release` and needs RHSM; updates after the next minor release need EUS repos. The source image must not be newer. |
| `redhat_kernel_version` | Installs and boots exactly this kernel, e.g. `5.14.0-687.66.1.el9_8` (version-release, no architecture), and keeps the upgrade from replacing it. It must be in the build's repos. |

For example, Rocky Linux 9.8 with its last kernel:

```yaml
catalog:
  operatingSystems:
    - id: rockylinux-9
      label: Rocky Linux 9
      fipsCapable: true
      stigCapable: true
      gpuCapable: true
      packerVars:
        redhat_releasever: "9.8"
        redhat_kernel_version: "5.14.0-687.66.1.el9_8"
```

Ubuntu builds get the newest kernel for their release from the archive.
Flatcar's kernel is part of the Flatcar release, so use a newer Flatcar image
for a newer kernel. Air-gapped builds install the kernel their OS package
bundle holds, so harvest the bundle again after changing these.

## FIPS images

Ticking **FIPS 140 mode** (offered for OSes with `fipsCapable: true`, by
default RHEL 9 and Rocky Linux 9) builds an image that boots in FIPS mode and
runs only FIPS-validated crypto on the Kubernetes path:

* **Kernel and OS.** Before provisioning, the build runs `fips-mode-setup
  --enable` (`fips=1` on every kernel command line, the dracut `fips` module,
  and the system-wide `FIPS` crypto policy for OpenSSL, GnuTLS, NSS and
  OpenSSH). It then reboots, so the rest of the build runs on the FIPS kernel.
* **Kubernetes.** kubelet, kubeadm, kubectl, cri-tools and kubernetes-cni come
  from the Nutanix/D2iQ FIPS RPM repo (GPG-checked). These are the same
  BoringCrypto builds NKP's FIPS clusters use. The `kube-*`, etcd and pause
  images are pre-pulled as `docker.io/mesosphere/*:vX.Y.Z_fips.0`.
* **Runtime.** containerd, its shim and runc come from the FIPS containerd
  bundle (BoringCrypto), pinned by sha256.
* **Verification.** goss fails the build unless:
  * `/proc/sys/crypto/fips_enabled` is 1
  * every boot entry has `fips=1`
  * the crypto policy is FIPS
  * the initramfs has the fips module
  * kubelet, kubeadm, kubectl, containerd, the shim and runc are all FIPS
    (BoringCrypto/GOFIPS140) builds
* **Naming.** Default image names gain `-fips`, e.g.
  `nkp-rockylinux-9-fips-release-1.36.1-<timestamp>.qcow2`.

Not every Kubernetes patch release has a FIPS build. Before a build starts, the
service checks that the FIPS repo has the requested version, and rejects it
otherwise (`fips.preflight`). Create clusters from the image with the FIPS
control plane. The build log prints the etcd version under "FIPS etcd image":

```sh
nkp create cluster nutanix --vm-image nkp-rockylinux-9-fips-release-1.36.1-… \
  --kubernetes-version v1.36.1+fips.0 --kubernetes-image-repository docker.io/mesosphere \
  --etcd-version 3.6.8+fips.0 --etcd-image-repository docker.io/mesosphere …
```

For air-gapped sites, point the `fips.*` values at mirrors.
`fips.kubernetesRpmRepo` may contain `{version}`. Users can't override FIPS
sources through extra variables.

Ubuntu FIPS isn't offered. It needs an Ubuntu Pro token for the FIPS kernel,
and there is no FIPS-built Kubernetes `.deb` source to install from.

**Running the UI on FIPS nodes.** The builder image is Ubuntu 24.04. Its
OpenSSL switches to FIPS mode by itself when the node's kernel has FIPS
enabled, and the image has no FIPS provider. Without an override, ssh in the
build pod fails with `PRNG is not seeded`, so Ansible reports the build VM
`UNREACHABLE`. The image sets `OPENSSL_FORCE_FIPS_MODE=0` to prevent this.
Builder images built before that change need the variable added through
`builder.extraEnv`:

```yaml
builder:
  extraEnv:
    - name: OPENSSL_FORCE_FIPS_MODE
      value: "0"
```

## GPU images

Ticking **Attach a GPU** (offered for OSes with `gpuCapable: true`: Ubuntu,
RHEL 9 and Rocky Linux 9) builds a node image with the NVIDIA driver baked in,
checked against a real GPU:

* **Picking the GPU.** The form lists the GPUs and vGPU profiles on the build
  cluster's hosts in Prism Central, with how many are free. Pick one that is
  free; the Nutanix Packer plugin attaches it to the build VM by name
  (`nutanix_gpu_name`). Before a build starts, the service checks the GPU is
  on that cluster, is NVIDIA, and has one free. With `gpu.discovery: false`,
  or when Prism Central can't be reached, type the name instead.
* **Driver.**
  * *Passthrough GPUs* get NVIDIA's data center driver, branch
    `gpu.nvidia.driverBranch` (default 580, a long-term support branch), with
    the open kernel modules (set `openKernelModules: false` for P4, P40, P100
    and V100). Ubuntu installs it from the Ubuntu archive with `ubuntu-drivers
    --gpgpu`, using Canonical's signed, prebuilt kernel modules. RHEL/Rocky
    install the `nvidia-driver:<branch>-open` module stream's compute-only
    packages from NVIDIA's CUDA repo (`gpu.nvidia.rpmRepo` to mirror it) and
    build the module with DKMS (from EPEL).
  * *vGPU profiles* get NVIDIA's vGPU guest driver. Only the NVIDIA Licensing
    Portal distributes it, so put it on a mirror and set
    `gpu.nvidia.vgpuDriver` (a `.run` for every OS, or an `.rpm` for RHEL/Rocky
    and a `.deb` for Ubuntu). Its version must be supported by the AHV hosts'
    vGPU manager. To license vGPUs from the image, add an
    `NVIDIA_VGPU_LICENSE_TOKEN` key (the NLS client configuration token) to the
    Nutanix credentials Secret; it is written to
    `/etc/nvidia/ClientConfigToken/` and `nvidia-gridd` is enabled.
* **Order of the build.** The build upgrades the OS and blocks nouveau
  (`ansible/os-update.yml`), then reboots into the newest kernel, together
  with the FIPS reboot, and checks the GPU is on the PCI bus. Next it
  installs the driver for the kernel the image boots, loads it, and fails
  unless `nvidia-smi` sees the GPU (`roles/gpu`, `install.yml`). goss checks
  `nvidia-smi` again at the end. `nvidia-persistenced` is enabled.
* **DISA STIG.** Driver files must come from packages, because fapolicyd
  trusts only packaged files. The data center driver always does; vGPU STIG
  builds need `vgpuDriver.rpm`.
* **UEFI.** GPUs with large BARs (A100, H100, ...) need UEFI. Add
  `boot_type=uefi` to the extra variables (Rocky Linux 9 already uses UEFI),
  and boot the nodes with UEFI too.
* **Naming.** Default image names gain `-gpu` or `-vgpu`, e.g.
  `nkp-ubuntu-24.04-gpu-release-1.36.1-<timestamp>.qcow2`.

Flatcar isn't offered. Its NVIDIA drivers are systemd-sysext images (see
`ansible/roles/gpu/README.md`), not something the build can install and check
this way.

To use the image, give the GPU workers the same GPU in their
`NutanixMachineTemplate` (`spec.template.spec.gpus: [{type: name, name:
"<GPU name>"}]`). The driver is already on the node, so deploy the NVIDIA GPU
Operator with `driver.enabled=false`. It still installs the container toolkit
and device plugin.

## DISA STIG images

**DISA STIG hardening** (OSes with `stigCapable: true`) always produces a FIPS
image, because FIPS mode is itself a STIG requirement (V-258230, CAT I). On
top of that:

1. **Remediation.** Near the end of provisioning, the `stig` Ansible role
   applies the SCAP Security Guide **DISA STIG profile** for the distribution
   (`ssg-rhel9-ds.xml` on RHEL, `ssg-rl9-ds.xml` on Rocky) with `oscap
   --remediate`. It uses a tailoring file that deselects only the rules a
   Kubernetes node can't meet:

   | Rule | Vuln ID | Why |
   |---|---|---|
   | IPv4/IPv6 forwarding off | V-257970, V-257974 | Pods are routed through the node; kubeadm requires `ip_forward=1`. |
   | firewalld active, default deny, ssh port | V-257936, V-257937, V-257940 | The CNI (Cilium) owns the node's packet filtering; firewalld rewriting the same tables breaks pod networking, and its default zone blocks kubelet, API server and CNI traffic. firewalld is installed and configured but masked. |
   | nfs-utils removed | V-257828 | kubelet needs `mount.nfs` for NFS PersistentVolumes (Nutanix Files). |
   | gssproxy removed | V-257832 | nfs-utils depends on gssproxy, so removing it also removes nfs-utils. |
   | user namespaces disabled | V-257816 | Container runtimes and `hostUsers: false` pods use them. The STIG allows this when it's documented. |

   Everything else is enforced, including fapolicyd deny-by-default,
   usbguard, auditd, AIDE, the DoD login banner, SSH and PAM settings, and the
   FIPS:STIG crypto policy. The non-RPM containerd/runc binaries are added to
   the fapolicyd trust database, and `/opt/cni/bin` is allowed so CNI plugins
   installed at runtime can run.

   The profile has no fix for some rules, so the build sets them itself:

   | Rule | Vuln ID | What the build does |
   |---|---|---|
   | GRUB superuser not root | V-257789 (CAT I) | Names the GRUB superuser `bootadmin` (`stig.grubSuperuser`) and regenerates `grub.cfg`. The GRUB password belongs to this user. |
   | Chrony uses only `server` | V-257945 | Replaces the OS's `pool` line with `server … iburst maxpoll 16` for `stig.ntpServers`, or the profile's DoD source `0.us.pool.ntp.mil` if that's empty. Servers from DHCP are still used. |
   | Authorized local accounts | V-258058 | Allows, besides the profile's RHEL 9 list, the accounts the image's packages create: `rpc`, `rpcuser` (nfs-utils), `fapolicyd`, `postfix`, `unbound` (libreswan) and `nvidia-persistenced` (GPU). Also allows the build user, which the build deletes after the final scan, and `stig.extraAuthorizedLocalUsers`. |
   | SSH MACs | V-257991, V-270178 | The profile's crypto-policy rule (V-258241) gives SSH the four approved MACs in a different order than its MAC rules expect, so these two rules can never pass. The tailoring expects the order the policy gives. |
   | Dotfile permissions | V-257889 | Applied again in the final step, because later build steps create new dotfiles. |
   | sudo SELinux elevation | V-272496 | Adds `%wheel ALL=(ALL) TYPE=sysadm_t ROLE=sysadm_r ALL` (`stig.sudoAdminGroup`). **wheel members must be mapped to SELinux `staff_u`** (`semanage login -a -s staff_u USER`); sudo refuses the role to the default `unconfined_u`. The image has no wheel members. A user with its own rule later in `/etc/sudoers.d`, such as cloud-init's node user, isn't affected. |

   The tailored values and allowed accounts are listed in `exceptions.md`.
   **Disk layout.** The STIG requires separate filesystems for `/var`,
   `/var/log`, `/var/log/audit`, `/var/tmp`, `/home` and `/tmp`. Cloud
   images have a single XFS root partition, and XFS can't shrink. So a STIG
   build stops cloud-init from growing the root partition and puts an LVM
   volume group (`vg_node`) in the rest of the build disk before the FIPS
   reboot:

   | Mount | Size | STIG mount options (set by the remediation) |
   |---|---|---|
   | `/var/log` | 8 GiB (kubelet keeps container logs in `/var/log/pods`) | nodev, nosuid, noexec |
   | `/var/log/audit` | 4 GiB | nodev, nosuid, noexec |
   | `/var/tmp` | 2 GiB | nodev, nosuid, noexec |
   | `/home` | 1 GiB | nodev, nosuid, noexec |
   | `/tmp` | 2 GiB | nodev, nosuid, noexec |
   | `/var` | the rest, at least 10 GiB | nodev |

   * **Disk size.** STIG builds need a disk of at least 40 GB.
   * **Nodes.** containerd, kubelet and etcd data lives on `/var`. Nodes are
     cloned onto disks larger than the image, and `grow-var-lv.service`
     grows `/var` into the extra space at boot.
   * **Changing the sizes.** Change the Packer variable `stig_partition_sizes`.
   * **Already-partitioned source image.** If the Prism Central source image
     already has these mounts (for example, one installed with a STIG
     kickstart), the build leaves them as they are.
2. **Final step**, after goss:
   * applies the last sudo rule (the build user is removed at shutdown)
   * starts a container through containerd, the shim and runc with
     fapolicyd enforcing
   * checks that untrusted executables are denied and CNI plugins are allowed
   * rebuilds the AIDE baseline
   * scans the finished image
3. **Evidence.** `results.xml`, `report.html`, `tailoring.xml` and
   `exceptions.md` (each exception with its justification, for your ISSM) are
   kept in the image at `/usr/share/image-builder/stig/`. The end of the build
   log lists the score and every open finding by CAT level.

Some findings need a site decision or a different disk image, so expect them
in the report until you address them:

* **GRUB password** (V-257787, CAT I). Add `STIG_GRUB_PASSWORD_HASH` (from
  `grub2-mkpasswd-pbkdf2`) to the Nutanix credentials Secret. To edit a boot
  entry at the console, sign in as the GRUB superuser (`bootadmin` unless
  you set `stig.grubSuperuser`) with that password.
* **Remote log host** (V-258149). Set `stig.remoteSyslog`.
* **Two DNS servers** (V-257948). `/etc/resolv.conf` comes from DHCP, so the
  scan passes only if the build network's DHCP announces two DNS servers.
  Set `stig.dnsServers` to make every node use your servers instead.
* **SSSD certificate mapping** (V-258132). Needed only for smart card (PKI)
  logins, which require the site's directory domain and mapping rules. If
  your nodes have no PKI logins, ask your ISSM to accept an exception in
  `stig.extraExceptions` (rule `sssd_enable_certmap`).
* **Disk encryption** (V-257879, CAT I). If your ISSM accepts Nutanix
  Data-at-Rest Encryption, add it to `stig.extraExceptions` with that
  justification.
* **Rocky Linux** always fails "vendor-supported OS" (V-257777, CAT I).
  DISA publishes the STIG for RHEL 9 only, so use RHEL 9 for an
  accreditation baseline.

The image covers the operating system STIG. The DISA **Kubernetes** STIG
(API server, kubelet configuration, and so on) applies to the cluster NKP
creates, not to the node image.

## Air-gapped builds

With `airgap.enabled`, a build can run where the build pods reach nothing but
Prism Central and the build VM's subnet. The VM boots from an image already
in Prism Central and installs everything from the UI's **artifact store**. It
gets every file over the SSH connection Packer already has, and downloads
nothing.

An air-gapped build needs three kinds of artifact in the store:

| Artifact | Where it comes from |
|---|---|
| NKP's containerd bundle, `containerd-<version>-d2iq.1-<distro>-<version>-x86_64[_fips].tar.gz` | The NKP air-gapped bundle's `image-artifacts/` directory |
| NKP's image bundle, `images/kubernetes-images-<version>-d2iq.1[-fips].tar`, which is loaded into containerd in place of pulling the kubeadm and pause images | The same `image-artifacts/images/` directory |
| An OS package bundle, `<k8s>_<os>_<os version>_x86_64[_fips][_stig][_gpu].tar.gz`: every OS, Kubernetes, STIG and GPU package the build installs, including the OS upgrade | A **harvesting build** (below), or `nkp create package-bundle` |

The NKP air-gapped bundle has no OS packages. NKP expects you to make them
with `nkp create package-bundle` on a connected machine. That bundle only has
NKP's own package list, which covers neither this builder's STIG and GPU
packages nor the OS upgrade. So make OS package bundles with harvesting
builds.

### 1. Harvest the OS packages, on a connected site

Run the same build you'll run air-gapped online, with **Network: Online, save
OS packages**. Use the same OS, Kubernetes version, FIPS/STIG/GPU options and
source image. It's an ordinary online build that also keeps every package it
downloads. At the end it stores them in the artifact store as the OS package
bundle for that combination, for example `1.36.2_rocky_9.8_x86_64_stig.tar.gz`,
named after the base image's OS version. Download it from the artifact list.

Use the **same source image**: download the cloud image once, use that file
for the harvesting build, and upload it to the air-gapped Prism Central too. A
bundle carries the packages that one base image needed. A newer image (Rocky's
`latest` qcow2 changes) may need packages the bundle doesn't have.

### 2. Fill the air-gapped store

On the air-gapped site:

1. Install the chart with `airgap.enabled: true`. The builder and UI images
   come from your internal registry.
2. Upload the base cloud image to Prism Central.
3. Under **Air-gapped artifacts**, click **Upload NKP folder** and pick the NKP
   air-gapped bundle's folder (for example `nkp-v2.19.1`). Only its
   `image-artifacts` files are uploaded (about 1.1 GB per release, about 50 MB
   of it per containerd bundle). **Upload files** takes single files instead,
   such as only the containerd bundles for your OSes and
   `kubernetes-images-*.tar`.
4. Upload the OS package bundles you harvested.

Each NKP release carries the containerd and images for its own Kubernetes
version: 2.18.0 has containerd 2.1.6 and Kubernetes 1.35.2, and 2.19.1 has
containerd 2.3.1 and 1.36.2. To build both, upload both releases'
`image-artifacts`.

### 3. Build

Pick **Network: Air-gapped** and the Prism Central source image. The form
checks the store has an OS package bundle, a containerd bundle and an image
bundle for the build. The build pod downloads them from the UI, and the
build's log starts with those downloads. Leave **OS package bundles** empty to
use the one named for the build. It's picked by the base image's OS version
and the build's options, falling back to the `nkp create package-bundle` name
without `_stig`/`_gpu`.

### What changes in an air-gapped build

* **Repos.** Every package repo on the VM is disabled before the first package
  is installed (including the FIPS and STIG steps' installs). The OS package
  bundles are then the only repos. pkgs.k8s.io, the D2iQ FIPS repo, EPEL and
  NVIDIA's repo aren't configured. Sysprep removes the bundles and restores
  the original repo files, so the image matches an online build.
* **Kubernetes.** kubelet, kubeadm, kubectl, kubernetes-cni and cri-tools
  come from the bundle. In harvesting and air-gapped builds, crictl comes from
  the cri-tools package rather than GitHub.
* **containerd.** NKP's bundle for the OS. Rocky Linux uses a Rocky bundle of
  any 9.x, or RHEL's (NKP has no Rocky FIPS bundles). Ubuntu needs its own
  release's bundle.
* **Images.** Loaded with `mindthegap import image-bundle`, then checked
  against `kubeadm config images list` and the pause image.
* **goss and mindthegap.** These come from the builder image and are uploaded
  to the VM. Online builds also upload goss now rather than downloading it.

### Limits

* Ubuntu, RHEL and Rocky Linux only.
* GPU on RHEL/Rocky only with a vGPU profile. NVIDIA's data center driver for
  them comes from a modular repo that can't be bundled. Ubuntu can use either.
  The vGPU guest driver must be in the store under its URL's file name.
* Package signatures aren't checked, since a bundle mixes packages from
  several signers. The store records each artifact's sha256, and build pods
  check it after downloading.
* **Extra packages** and extra variables that install software need their
  packages in the harvested bundle, so set them on the harvesting build too.
* Behind an nginx ingress, allow large uploads with
  `nginx.ingress.kubernetes.io/proxy-body-size: "0"` and
  `nginx.ingress.kubernetes.io/proxy-request-buffering: "off"`. Traefik
  needs nothing.

The same works without the UI. Put the artifacts in a directory and pass
`airgap_artifacts_dir=<dir>` (and optionally `airgap_os_package_bundles`) in
`PACKER_VAR_FILES`. For harvesting, pass `airgap_harvest_dir=<dir>`. See
`images/capi/ansible/roles/airgap`.

## Prerequisites

* A Kubernetes cluster to run the service, such as the NKP management cluster.
* A registry the cluster can pull from.
* Network access from the UI pod to Prism Central on 9440, if GPU discovery
  is on (`gpu.discovery`).
* Network access from the build pods:
  * Prism Central on 9440.
  * **SSH (22) to the build VM's subnet.** Ansible connects to the VM directly
    from the pod.
  * The internet, or your mirrors/proxy, for pkgs.k8s.io, cloud images, OS
    packages and so on. Air-gapped builds need none of this (see
    [Air-gapped builds](#air-gapped-builds)).
* A Prism Central user that can create and delete VMs and images on the target
  cluster.

## Build and publish the images

```sh
cd webui
make push REGISTRY=registry.example.com/nkp TAG=v0.1.0
```

This builds two images:

* `nkp-image-builder-webui`: this service (distroless, about 20 MB).
* `nkp-image-builder`: the job image from `../images/capi/Dockerfile`, with
  Packer, Ansible and the Nutanix Packer plugin preinstalled.

## Install

```yaml
# my-values.yaml
image:
  repository: registry.example.com/nkp/nkp-image-builder-webui
  tag: v0.1.0
builder:
  image:
    repository: registry.example.com/nkp/nkp-image-builder
    tag: v0.1.0
nutanix:
  existingSecret: prism-central-creds   # or fill nutanix.credentials.*
defaults:
  clusterName: pe-cluster-01
  subnetName: build-subnet
catalog:
  kubernetesVersions: [v1.34.2, v1.33.5]  # what your NKP release supports
auth:
  basic:
    enabled: true
    password: change-me
ingress:
  enabled: true
  className: nginx
  annotations:
    nginx.ingress.kubernetes.io/proxy-read-timeout: "3600"
    nginx.ingress.kubernetes.io/proxy-buffering: "off"
  hosts:
    - host: image-builder.example.com
      paths: [{path: /, pathType: Prefix}]
```

```sh
kubectl create namespace nkp-image-builder
kubectl -n nkp-image-builder create secret generic prism-central-creds \
  --from-literal=NUTANIX_ENDPOINT=pc.example.com \
  --from-literal=NUTANIX_PORT=9440 \
  --from-literal=NUTANIX_INSECURE=false \
  --from-literal=NUTANIX_USERNAME=svc-image-builder \
  --from-literal=NUTANIX_PASSWORD='…'

helm upgrade --install nkp-image-builder charts/nkp-image-builder \
  -n nkp-image-builder -f my-values.yaml
```

See [values.yaml](charts/nkp-image-builder/values.yaml) for every option,
including the OS catalog, build resources, node selectors, TTL and timeouts.

## Use the image in NKP

When a build succeeds, its image name appears in Prism Central → Images. Pass
that name when you create a cluster:

```sh
nkp create cluster nutanix --vm-image nkp-ubuntu-22.04-release-1.34.2-20261105143022.qcow2 --kubernetes-version 1.34.2 …
```

Keep the image's Kubernetes version within the versions your NKP release
supports.

## Security notes

* Anyone who can reach the UI can start builds with the configured Prism
  Central credentials. Enable `auth.basic`, or put the UI behind an
  authenticating proxy (oauth2-proxy, an ingress with SSO).
* The UI's ServiceAccount can create, update and delete Secrets in its namespace
  (for per-build credential overrides), but it cannot read or list them.
* With GPU discovery on (`gpu.discovery`, the default when `gpu.enabled`), the
  UI pod gets the Prism Central credentials as environment variables, to list
  the build cluster's GPUs. Turn discovery off to keep them out of the UI pod;
  users then type the GPU name.
* Build pods run as non-root with all capabilities dropped and no API token.
* Extra Packer variables go through a deny-list that blocks credentials, SSH
  settings, `custom_post_processor_command` and custom ansible roles. Set
  `features.allowExtraVars: false` to turn off free-form variables entirely.
* POST requests must be `application/json`, and cross-origin requests are
  rejected (CSRF protection).

## Develop

```sh
make test                       # unit tests (uses client-go fake clientset)
make run                        # run against current kubeconfig using hack/dev-config.json
make lint-chart
make scan                       # build the UI image; fail on any CVE that has a fix (Trivy)
make vulncheck                  # govulncheck over the Go code and modules
```

The UI image is the Go binary on distroless `static-debian13:nonroot`, so
scanners report CVEs from the Go release and modules compiled into it. To clear
new ones, raise `GO_VERSION` in the Dockerfile to the latest patch of a
supported Go release, update go.mod (`go get -u ./... && go mod tidy`), and
rebuild.

## Limitations

* Windows builds are not offered. The Windows Nutanix flow needs a separate
  unattend/ISO step and different credentials.
* Build history lasts only as long as the Jobs. Logs are gone after the TTL.
* The service builds one image per Job in the release namespace. There is no
  queueing; use `builder.resources` and namespace quotas to limit concurrency.
