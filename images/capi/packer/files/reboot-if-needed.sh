#!/usr/bin/env bash
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# The build's one reboot, after the OS upgrade (ansible/os-update.yml) and
# the FIPS and STIG disk steps, when any of them needs it: FIPS mode (fips=1)
# and the STIG filesystems take effect at boot, nouveau stays off a GPU only
# from the next boot, and a new kernel runs only after one. Everything after
# it, including the removal of the old kernels, runs on the kernel the image
# boots.
#
# Before rebooting it creates /run/image-builder-rebooting. /run is a tmpfs,
# so only a reboot removes it, and the build's next step waits until it's gone
# rather than run on the old boot while it shuts down.
#
# Runs as root. FIPS_ENABLED and GPU_ENABLED are "true" or "false".
set -o errexit -o nounset -o pipefail

running="$(uname -r)"
if command -v grubby >/dev/null 2>&1; then
  default="$(grubby --default-kernel)"
  default="${default##*/vmlinuz-}"
else
  # GRUB boots the newest kernel by default (Ubuntu). Flatcar has none here.
  default="$( (ls -1 /boot/vmlinuz-* 2>/dev/null || true) | sed 's|^/boot/vmlinuz-||' | sort -V | tail -n 1)"
fi

reasons=()
[[ "${FIPS_ENABLED:-false}" == "true" ]] && reasons+=("FIPS mode")
[[ "${GPU_ENABLED:-false}" == "true" ]] && reasons+=("nouveau blocked for the GPU")
[[ -n "${default}" && "${default}" != "${running}" ]] && reasons+=("kernel ${default} (running ${running})")

if [[ ${#reasons[@]} -eq 0 ]]; then
  echo "No reboot needed: running ${running}, the kernel the image boots."
  exit 0
fi

reason_list="$(printf '%s; ' "${reasons[@]}")"
echo "Rebooting for: ${reason_list%; }"
touch /run/image-builder-rebooting
systemctl reboot
