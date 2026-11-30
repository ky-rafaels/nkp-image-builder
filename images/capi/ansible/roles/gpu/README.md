# GPU driver installation

# Attached GPU (Nutanix)

Nutanix builds can attach a GPU to the build VM and bake in the NVIDIA driver
for it, checked against that GPU. Set `nutanix_gpu_name` to the GPU or vGPU
profile name Prism Central shows on the build cluster's hosts:

```sh
echo '{"nutanix_gpu_name": "NVIDIA L40S"}' > gpu.json
PACKER_VAR_FILES=gpu.json make build-nutanix-ubuntu-2404
```

1. `ansible/os-update.yml` upgrades the OS (the `setup` role), blocks
   nouveau and rebuilds the initramfs. Packer then reboots into the newest
   kernel (`packer/files/reboot-if-needed.sh`, the same reboot as FIPS), and
   `packer/files/gpu/check-gpu.sh` checks the GPU is on the PCI bus.
2. `node.yml` runs `tasks/install.yml` after the node role:
   * passthrough GPU: NVIDIA's data center driver, branch
     `gpu_nvidia_driver_branch` (default 580). Ubuntu uses `ubuntu-drivers
     install --gpgpu nvidia:<branch>-server[-open]` (signed, prebuilt kernel
     modules from the Ubuntu archive). RHEL/Rocky use the compute-only packages
     of NVIDIA's `nvidia-driver:<branch>-open` (or `-dkms`) module stream, with
     DKMS.
   * vGPU profile (`gpu_nvidia_vgpu_driver_url` set): NVIDIA's vGPU guest
     driver (`.run`, `.rpm` or `.deb`) from that URL, and the optional
     `gpu_nvidia_vgpu_license_token` (`$NVIDIA_VGPU_LICENSE_TOKEN`).
3. `tasks/verify.yml` loads the module and fails the build unless
   `nvidia-smi` sees the GPU and the module is installed for the default boot
   kernel. goss checks `nvidia-smi -L` again.

Ubuntu, RHEL 9 and Rocky Linux 9 only; the variables are in
`packer/nutanix/variables.pkr.hcl` (`nutanix_gpu_name`, `gpu_nvidia_*`) and
`defaults/main.yml`. This path doesn't use `gpu_vendor` or
`node_custom_roles_pre`; the sections after "Attached GPU" describe that
separate flow.

## NKP's NVIDIA GPU Operator needs `RUNTIME_CONFIG_SOURCE`

The image has no NVIDIA container toolkit. The GPU Operator's toolkit pod
installs it when the node joins, adds an `nvidia` runtime drop-in to
`/etc/containerd/conf.d/99-nvidia.toml` and restarts containerd. Toolkit 1.19
(GPU Operator 26.3, NKP 2.19) builds that drop-in from `containerd config
dump`, which containerd 2.3 prints as config version 4. The image's
`/etc/containerd/config.toml` is version 3, like NKP's own node images, and
CAREN's containerd patches (e.g. metrics) only work with version 3. containerd
won't start with a drop-in newer than its root config ("drop-in config version
4 higher than root config version 3"). The node's containerd stays down and
the GPU Operator pods stay in ContainerCreating with "connect: connection
refused" on containerd.sock.

Point the toolkit at the config file instead, in the NVIDIA GPU Operator
app's configuration (Helm values) before GPU nodes join:

```yaml
toolkit:
  env:
    - name: RUNTIME_CONFIG_SOURCE
      value: file=/etc/containerd/config.toml
```

The drop-in is then version 3. This also works on DISA STIG images: fapolicyd
lets containerd and runc, which are trusted and run as root, run the toolkit
from `/usr/local/nvidia/toolkit`, so no extra fapolicyd rule is needed.

# Driver in `node_custom_roles_pre`

The GPU drivers have to be installed via the `node_custom_roles_pre` option to avoid an issue where, should a
dist-upgrade install a new kernel,
the driver won't work when the image is booted. This is because the DKMS hook doesn't run when the driver
is installed after the kernel has been installed. To get around this, we install the drivers first.

# NVIDIA vGPU

To install the NVIDIA vGPU driver as part of the image build process, you must have a `.run` file and `.tok` file from
NVIDIA ready and available from an S3 endpoint. 
Once done you need to reference those files in your packer file.

_This is because NVIDIA place the vGPU drivers behind a licensing wall which means you can't just use the standard
installation process for them._
_NVIDIA, as of July 2023, no longer support an internal licensing server being hosted by a customer._
_This role currently doesn't support installing the publicly available drivers._

An example of the fields you need are defined below. Make sure to review and change any fields where required.
If the gridd configuration or licensing .tok file are not required then you can omit the `gridd_feature_type`
and `nvidia_tok_location` respectively.
If you're using CEPH S3 add `gpu_nvidia_ceph=true` in the `ansible_user_vars` field.

```json
{
  "ansible_user_vars": "gpu_vendor=nvidia nvidia_s3_url=https://s3-endpoint nvidia_bucket=nvidia nvidia_bucket_access=ACCESS_KEY nvidia_bucket_secret=SECRET_KEY nvidia_installer_location=NVIDIA-Linux-x86_64-525.85.05-grid.run nvidia_tok_location=client_configuration_token.tok gridd_feature_type=4",
  "node_custom_roles_pre": "gpu"
}

```

The `nvidia` custom role does not make use of the `load_additional_components->s3` role due to a conflict that can occur
when attempting to also use other aspects of `load_additional_components`.
As the `nvidia` role is loaded as part of `node_custom_roles_pre`, it means that `load_additional_components` could be
called out of order.

As a result they now require a `.tok` file to be available for licensing via their cloud services.
This file contains sensitive information and is unique to the company/license to which it is provided.

# AMD

Installing the AMD GPU driver is much more straightforward due to the public availability of the drivers.

An example of the fields you need are defined below. Make sure to review and change any fields where required.

```json
{
  "ansible_user_vars": "gpu_vendor=amd amd_version=6.0.2 amd_deb_version=6.0.60002-1 amd_usecase=dkms",
  "node_custom_roles_pre": "gpu"
}

```

_**It is highly recommended you read through
the [AMDGPU_Installer use-cases](https://rocm.docs.amd.com/projects/install-on-linux/en/latest/how-to/amdgpu-install.html#use-cases)
first to ensure you supply the correct one.**_

_**For example, using the `rocm` use case will install +24GB of libraries as
well as the driver so your disk size will need to compensate for this.**_

# Flatcar NVIDIA (sysext)

On Flatcar, NVIDIA drivers are installed via the [systemd-sysext](https://www.flatcar.org/docs/latest/setup/customization/using-nvidia/#prebuilt-sysext-method) mechanism instead of DKMS.
Pre-built driver sysext images are built with every Flatcar release and contain signed kernel modules.
The nvidia-runtime sysext provides container runtime integration.

The following variables are available:

| Variable | Default | Description |
|----------|---------|-------------|
| `gpu_flatcar_nvidia_sysext_name` | `nvidia-drivers-570` | Driver sysext identifier written to `/etc/flatcar/enabled-sysext.conf` |
| `gpu_flatcar_nvidia_runtime_url` | _(empty)_ | URL to download the nvidia-runtime `.raw` sysext image |
| `gpu_flatcar_nvidia_runtime_filename` | _(empty)_ | Filename of the nvidia-runtime `.raw` image |

Example packer configuration:

```json
{
  "ansible_user_vars": "gpu_vendor=nvidia gpu_flatcar_nvidia_sysext_name=nvidia-drivers-570 gpu_flatcar_nvidia_runtime_url=https://extensions.flatcar.org/extensions/nvidia-runtime-v1.17.9-x86-64.raw gpu_flatcar_nvidia_runtime_filename=nvidia-runtime-v1.17.9-x86-64.raw",
  "node_custom_roles_pre": "gpu"
}
```
