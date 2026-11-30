build {
  sources = ["source.nutanix.node"]

  post-processor "shell-local" {
    environment_vars = [
      "CUSTOM_POST_PROCESSOR=${var.custom_post_processor}"
    ]
    inline = [
      "if [ \"$CUSTOM_POST_PROCESSOR\" != \"true\" ]; then exit 0; fi",
      var.custom_post_processor_command,
    ]
  }

  provisioner "shell" {
    environment_vars = [
      "BUILD_NAME=${var.build_name}",
      "PYPY_HTTP_SOURCE=${var.pypy_http_source}",
    ]
    execute_command = "BUILD_NAME=${var.build_name}; if [[ \"$${BUILD_NAME}\" == *\"flatcar\"* ]]; then sudo {{.Vars}} -S -E bash '{{.Path}}'; fi"
    script          = "./packer/files/flatcar/scripts/bootstrap-flatcar.sh"
  }

  # Air-gapped and harvesting builds, before the FIPS and STIG steps install
  # their first packages: make the uploaded OS package bundles the only
  # repos, or keep every package downloaded (ansible/airgap-prepare.yml). A
  # no-op otherwise.
  provisioner "ansible" {
    ansible_env_vars = local.ansible_env_vars
    extra_arguments  = local.ansible_extra_arguments
    playbook_file    = "./ansible/airgap-prepare.yml"
    user             = "builder"
  }

  # Upgrade the OS first, so the kernel the image boots is installed before
  # the FIPS, STIG and GPU steps, and with a GPU attached keep nouveau off it
  # (ansible/os-update.yml). The reboot below boots that kernel, and node.yml
  # removes the others. A no-op on Flatcar.
  provisioner "ansible" {
    ansible_env_vars = local.ansible_env_vars
    extra_arguments  = local.ansible_extra_arguments
    playbook_file    = "./ansible/os-update.yml"
    user             = "builder"
  }

  # FIPS: switch the VM to FIPS mode (every installed kernel gets fips=1),
  # applied by the reboot below, so everything after it (including goss) runs
  # on the FIPS kernel. A no-op when fips_enabled is false.
  provisioner "shell" {
    environment_vars = [
      "FIPS_ENABLED=${local.fips_enabled}",
      "http_proxy=${var.http_proxy}",
      "https_proxy=${var.https_proxy}",
      "no_proxy=${var.no_proxy}",
    ]
    execute_command = "sudo {{.Vars}} -S -E bash '{{.Path}}'"
    script          = "./packer/files/fips/enable-fips.sh"
  }

  # DISA STIG: separate /var, /var/log, /var/log/audit, /var/tmp, /home and
  # /tmp filesystems, mounted by the reboot below. No-op unless stig_enabled.
  provisioner "shell" {
    environment_vars = [
      "STIG_ENABLED=${var.stig_enabled}",
      "STIG_PARTITION_SIZES=${var.stig_partition_sizes}",
      "http_proxy=${var.http_proxy}",
      "https_proxy=${var.https_proxy}",
      "no_proxy=${var.no_proxy}",
    ]
    execute_command = "sudo {{.Vars}} -S -E bash '{{.Path}}' create"
    script          = "./packer/files/stig/stig-partitions.sh"
  }

  # The build's one reboot, when FIPS mode, the STIG filesystems, the GPU or
  # a new kernel needs it.
  provisioner "shell" {
    environment_vars = [
      "FIPS_ENABLED=${local.fips_enabled}",
      "GPU_ENABLED=${local.gpu_enabled}",
    ]
    execute_command   = "sudo {{.Vars}} -S -E bash '{{.Path}}'"
    expect_disconnect = true
    script            = "./packer/files/reboot-if-needed.sh"
  }

  # Wait for the VM to come back from that reboot: the marker the reboot step
  # left in /run (a tmpfs) is there until the new boot. Packer retries the
  # connection while the VM is down and this step while it's still shutting
  # down; without a reboot it passes at once.
  provisioner "shell" {
    execute_command     = "sudo bash '{{.Path}}'"
    inline              = ["if [ -e /run/image-builder-rebooting ]; then echo 'Waiting for the reboot...'; sleep 10; exit 1; fi; echo \"Booted $(uname -r)\""]
    max_retries         = 60
    start_retry_timeout = "15m"
  }

  provisioner "shell" {
    environment_vars = ["FIPS_ENABLED=${local.fips_enabled}"]
    execute_command  = "sudo {{.Vars}} -S -E bash '{{.Path}}'"
    script           = "./packer/files/fips/verify-fips.sh"
  }

  provisioner "shell" {
    environment_vars = [
      "STIG_ENABLED=${var.stig_enabled}",
      "BUILD_USER=${var.ssh_username}",
    ]
    execute_command = "sudo {{.Vars}} -S -E bash '{{.Path}}' finish"
    script          = "./packer/files/stig/stig-partitions.sh"
  }

  # GPU: back from the reboot, check the attached GPU is on the PCI bus and
  # nouveau stayed off it, so node.yml can build the NVIDIA driver for the
  # running kernel (the one the image boots), load it, and check it with
  # nvidia-smi. A no-op without a GPU.
  provisioner "shell" {
    environment_vars = [
      "GPU_ENABLED=${local.gpu_enabled}",
      "GPU_NAME=${var.nutanix_gpu_name}",
    ]
    execute_command = "sudo {{.Vars}} -S -E bash '{{.Path}}'"
    script          = "./packer/files/gpu/check-gpu.sh"
  }

  provisioner "ansible" {
    ansible_env_vars = local.ansible_env_vars
    extra_arguments  = local.ansible_extra_arguments
    playbook_file    = "./ansible/node.yml"
    user             = "builder"
  }

  provisioner "goss" {
    arch           = var.goss_arch
    download_path  = local.goss_download_path
    format         = var.goss_format
    format_options = var.goss_format_options
    goss_file      = var.goss_entry_file
    inspect        = var.goss_inspect_mode
    skip_install   = local.goss_local_binary != "" # node.yml uploaded it from the build pod
    tests          = [var.goss_tests_dir]
    url            = var.goss_url
    use_sudo       = true
    vars_file      = var.goss_vars_file
    vars_inline = {
      ARCH                                   = "amd64"
      OS                                     = lower(var.distro_name)
      OS_VERSION                             = lower(var.distribution_version)
      PROVIDER                               = "nutanix"
      containerd_enable_limit_no_file        = var.containerd_enable_limit_no_file
      containerd_gvisor_runtime              = var.containerd_gvisor_runtime
      containerd_gvisor_version              = var.containerd_gvisor_version
      containerd_image_pull_progress_timeout = (var.containerd_image_pull_progress_timeout != null ? var.containerd_image_pull_progress_timeout : "")
      containerd_version                     = local.containerd_version
      fips_enabled                           = local.fips_enabled
      gpu_enabled                            = local.gpu_enabled
      kubernetes_build_metadata              = local.kubernetes_build_metadata
      kubernetes_cni_deb_version             = (var.kubernetes_cni_deb_version != null ? var.kubernetes_cni_deb_version : "")
      kubernetes_cni_rpm_version             = split("-", var.kubernetes_cni_rpm_version != null ? var.kubernetes_cni_rpm_version : "")[0]
      kubernetes_cni_source_type             = var.kubernetes_cni_source_type
      kubernetes_cni_version                 = replace(var.kubernetes_cni_semver, "v", "")
      kubernetes_deb_version                 = var.kubernetes_deb_version
      kubernetes_rpm_version                 = split("-", var.kubernetes_rpm_version)[0]
      kubernetes_source_type                 = var.kubernetes_source_type
      kubernetes_version                     = replace(var.kubernetes_semver, "v", "")
      pause_image                            = var.pause_image
      remove_unbooted_kernels                = var.remove_unbooted_kernels
    }
    version = var.goss_version
  }

  # DISA STIG: deferred rules, runtime checks under fapolicyd, AIDE baseline
  # and the final scan. Runs last, before shutdown_command deletes the build
  # user. This step removes the build user's NOPASSWD sudo and leaves it
  # password sudo only, hence the password on stdin here and in
  # shutdown_command.
  provisioner "shell" {
    environment_vars = [
      "STIG_ENABLED=${var.stig_enabled}",
      "BUILD_USER=${var.ssh_username}",
    ]
    execute_command = "echo '${var.ssh_password}' | sudo -S {{.Vars}} -E bash '{{.Path}}'"
    script          = "./packer/files/stig/finalize-stig.sh"
  }
}
