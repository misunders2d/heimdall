#!/bin/bash
# Inert employee dependencies only. Never starts/reloads Heimdall or chat adapters.
set -euo pipefail
mode=${1:-install}
repo=$(cd -- "$(dirname -- "$0")/../.." && pwd)
pack=/root/.pi/agent/git/github.com/misunders2d/misunderstood-pi-pack
# Newest root nvm Node that carries the Pi package (override with NODE_ROOT).
node_root=${NODE_ROOT:-}
if [[ -z $node_root ]]; then
  for candidate in $(ls -d /root/.nvm/versions/node/v*/ 2>/dev/null | sort -V); do
    [[ -d ${candidate}lib/node_modules/@earendil-works/pi-coding-agent ]] && node_root=${candidate%/}
  done
fi
root=/opt/assistant
emp_home=/var/lib/heimdall-employee
mounts=(AGENTS.md skills pi/extensions pi/extensions/.secrets pi/extensions/.shared/helium10-policy.ts pi/scripts/native-mcp-compat.mjs runtime/node runtime/pi)
if [[ $mode == undo ]]; then
  for ((i=${#mounts[@]}-1;i>=0;i--)); do
    target=$root/${mounts[i]}
    unit=$(systemd-escape --path --suffix=mount "$target")
    mountpoint -q "$target" && umount "$target"
    rm -f "/etc/systemd/system/local-fs.target.wants/$unit" "/etc/systemd/system/$unit"
  done
  # Preserve employee OAuth/transcripts and shared files for audit/rollback.
  echo 'Unmounted employee dependencies; files and employee state preserved.'
  exit
fi
[[ $mode == install && $(id -u) == 0 && $(id -u heimdall-employee) == 997 && -n $node_root ]]
# Only a root nvm Node directory may be chmodded (NODE_ROOT is operator input).
[[ $node_root =~ ^/root/\.nvm/versions/node/v[0-9][0-9A-Za-z.+-]*$ && -d $node_root && ! -L $node_root && $(readlink -f "$node_root") == "$node_root" ]] || { echo "refuse NODE_ROOT $node_root: not /root/.nvm/versions/node/v*" >&2; exit 1; }
[[ ! -L $root ]]
# MEL-846: refuse (never chmod) before any mount when the employee uid can
# reach /root or the owner's native homes. Mode 711 still lets known paths
# through: /root/.claude/projects and /root/.codex/sessions hold owner
# transcripts. Fix: chmod 700 /root.
for path in /root /root/.claude /root/.codex /root/.pi /root/.omp; do
 [[ -e $path ]] || continue
 if runuser -u heimdall-employee -- test -x "$path" || runuser -u heimdall-employee -- test -r "$path"; then
  echo "refuse: $path is accessible to heimdall-employee; run chmod 700 /root, then rerun" >&2
  exit 1
 fi
done
install -d -m 0755 "$root" "$root/pi" "$root/pi/scripts" "$root/runtime" "$root/heimdall" "$root/bin"
# MEL-846: an npm upgrade can leave the Pi package 0700 ("Cannot find module
# 'jiti'" in every employee turn). Only the node binary and the Pi package get
# a+rX; the pack, its .secrets and the 0600 guard source are never chmodded.
chmod a+rx "$node_root/bin/node"
chmod -R a+rX "$node_root/lib/node_modules/@earendil-works/pi-coding-agent"
bind_ro() {
 local source=$1 target=$root/$2 unit
 unit=$(systemd-escape --path --suffix=mount "$target")
 # Canonical hub layout: $root/AGENTS.md and $root/skills already ARE the
 # shared sources. Never bind them read-only over themselves (that froze the
 # live rules file and skills checkout); drop any such self-mount and unit.
 if [[ $(readlink -f "$target") == "$(readlink -f "$source")" ]]; then
  mountpoint -q "$(readlink -f "$target")" && umount "$(readlink -f "$target")"
  rm -f "/etc/systemd/system/local-fs.target.wants/$unit" "/etc/systemd/system/$unit"
  return 0
 fi
 if [[ -d $source ]]; then [[ -d $target ]] || install -d -m 0755 "$target"; else [[ -e $target ]] || install -m 0644 /dev/null "$target"; fi
 :
 if mountpoint -q "$target" && [[ $(stat -Lc '%d:%i' "$source") != $(stat -Lc '%d:%i' "$target") ]]; then umount "$target"; fi
 if ! mountpoint -q "$target"; then mount --bind "$source" "$target"; mount --make-private "$target"; mount -o remount,bind,ro,nosuid,nodev "$target"; fi
 mount --make-private "$target"
 [[ $(stat -Lc '%d:%i' "$source") == $(stat -Lc '%d:%i' "$target") ]]
 [[ $(findmnt -n -o VFS-OPTIONS --target "$target") == *ro* ]]
 cat > "/etc/systemd/system/$unit" <<UNIT
[Unit]
Description=Heimdall employee read-only dependency ($2)
Before=heimdall.service
[Mount]
What=$source
Where=$target
Type=none
Options=bind,ro,nosuid,nodev,private
[Install]
WantedBy=local-fs.target
UNIT
 install -d -m 0755 /etc/systemd/system/local-fs.target.wants
 ln -sfn "../$unit" "/etc/systemd/system/local-fs.target.wants/$unit"
}
bind_ro "$(readlink -f /root/.pi/agent/AGENTS.md)" AGENTS.md
bind_ro "$(readlink -f /root/.agents/skills)" skills
bind_ro "$pack/extensions" pi/extensions
install -d -m 0755 "$root/heimdall/empty"
bind_ro "$root/heimdall/empty" pi/extensions/.secrets
# Public guard code only; keep live 0600 source permissions unchanged.
install -m 0644 "$pack/extensions/.shared/helium10-policy.ts" "$root/heimdall/helium10-policy.ts"
bind_ro "$root/heimdall/helium10-policy.ts" pi/extensions/.shared/helium10-policy.ts
bind_ro "$pack/scripts/native-mcp-compat.mjs" pi/scripts/native-mcp-compat.mjs
bind_ro "$node_root/bin/node" runtime/node
bind_ro "$node_root/lib/node_modules/@earendil-works/pi-coding-agent" runtime/pi
# One guard dependency is mode 0600 in the live pack. Expose only that reviewed
# source file; do not chmod the live checkout or expose the .secrets subtree.
install -m 0644 "$repo/deploy/employee/employee-guard.ts" "$repo/deploy/employee/pi-employee-cli.mjs" "$repo/deploy/employee/google-runtime.mjs" "$repo/deploy/employee/google-tools.mjs" "$repo/deploy/employee/google-workspace.py" "$root/heimdall/"
install -m 0755 "$repo/deploy/employee/pi" "$root/bin/pi"
# Claude and Codex are ELF binaries: copy them (root 0755) instead of binding
# owner homes. Codex lives under /root/.codex, an owner auth directory that is
# never bound. Codex 0.172+ spawns helpers from its own directory
# (codex-code-mode-host, codex-exec-server), so each executable ELF named
# <engine>-* next to the resolved binary is copied too; nothing else there is
# (Claude's versions directory holds only version-named files). Managed
# <engine>-* helpers no longer shipped upstream are removed. Rerun after every
# harness upgrade.
#
# A standalone release (Codex 0.172+: <release>/bin/<engine> beside
# <release>/<engine>-package.json, with codex-path/rg and
# codex-resources/{bwrap,voice/}) is mirrored whole instead (copy_release):
# Codex finds its bundled bwrap and rg through that package layout. The copy is
# staged, made root-owned and not group/world-writable, then swapped in; a
# flattened runtime/<engine> from an earlier install is replaced, stale flat
# helpers included. Symlinks leaving the release and special files refuse.
copy_release() {
 local name=$1 src=$2 pkg=$3 dir stage old link
 dir=$root/runtime/$name
 [[ $pkg/bin/$name -ef $src && ! -L $pkg ]] || { echo "refuse $name: $src is not $pkg/bin/$name" >&2; exit 1; }
 [[ ! -e $dir || ! $pkg -ef $dir ]] || { echo "refuse $name: $pkg is already $dir" >&2; exit 1; }
 if [[ -n $(find "$pkg" ! -type f ! -type d ! -type l -print -quit) ]]; then
  echo "refuse $name: $pkg holds special files" >&2; exit 1
 fi
 while IFS= read -r -d '' link; do
  [[ $(readlink -f "$link") == "$pkg"/* ]] || { echo "refuse $name: symlink $link leaves $pkg" >&2; exit 1; }
 done < <(find "$pkg" -type l -print0)
 install -d -m 0755 "$root/runtime"
 rm -rf -- "$root/runtime/.$name."*  # staging an interrupted run left
 stage=$(mktemp -d "$root/runtime/.$name.XXXXXX")
 cp -a --no-preserve=ownership "$pkg/." "$stage/"
 if [[ -L $stage/$name || ! -e $stage/$name ]]; then ln -sfn "bin/$name" "$stage/$name"; fi
 [[ $stage/$name -ef $stage/bin/$name ]] || { rm -rf -- "$stage"; echo "refuse $name: $pkg/$name is not bin/$name" >&2; exit 1; }
 chown -R -h root:root "$stage"
 chmod -R go-w,a+rX "$stage"
 if [[ -e $dir || -L $dir ]]; then
  old=$stage.old
  mv -T -- "$dir" "$old"
 fi
 mv -T -- "$stage" "$dir"
 [[ -z ${old:-} ]] || rm -rf -- "$old"
 ln -sfn "../runtime/$name/$name" "$root/bin/$name"
}
copy_engine() {
 local name=$1 src srcdir dir target helper keep=' '
 local -a helpers=()
 dir=$root/runtime/$name
 target=$dir/$name
 src=$(readlink -f "$2") || return 0
 [[ -f $src ]] || { echo "skip $name: $2 not installed"; return 0; }
 # Never a wrapper script, and never the managed copy itself.
 head -c4 "$src" | cmp -s - <(printf '\177ELF') || { echo "refuse $name: $src is not an ELF executable" >&2; exit 1; }
 [[ ! -e $target || ! $src -ef $target ]] || { echo "refuse $name: $src is already $target" >&2; exit 1; }
 srcdir=${src%/*}
 if [[ ${srcdir##*/} == bin && -f ${srcdir%/*}/$name-package.json ]]; then
  copy_release "$name" "$src" "${srcdir%/*}"
  return 0
 fi
 # A flattened copy only: a mirrored release here is replaced by files.
 [[ ! -d $dir/bin ]] || rm -rf -- "$dir"
 for helper in "$srcdir/$name"-*; do
  [[ -e $helper || -L $helper ]] || continue
  [[ $helper -ef $src ]] && continue
  if [[ -f $helper && ! -L $helper && -x $helper ]] && head -c4 "$helper" | cmp -s - <(printf '\177ELF'); then
   helpers+=("$helper")
   keep+="${helper##*/} "
  else
   echo "skip $name helper $helper: not a regular executable ELF"
  fi
 done
 install -D -o root -g root -m 0755 "$src" "$target"
 for helper in "${helpers[@]}"; do install -o root -g root -m 0755 "$helper" "$dir/"; done
 for helper in "$dir/$name"-*; do
  [[ -e $helper || -L $helper ]] || continue
  [[ $keep == *" ${helper##*/} "* ]] || { rm -f -- "$helper"; echo "removed stale $name helper ${helper##*/}"; }
 done
 ln -sfn "../runtime/$name/$name" "$root/bin/$name"
}
copy_engine claude /root/.local/bin/claude
copy_engine codex /root/.local/bin/codex
# OMP is not copied: /root/.bun/bin/omp is the pack's owner-only wrapper, and
# runtime/omp/omp is already the managed root 0755 ELF that owner OMP runs.
link_engine() {
 local name=$1 target
 target=$root/runtime/$name/$name
 [[ -f $target ]] || { echo "skip $name: $target not installed"; return 0; }
 head -c4 "$target" | cmp -s - <(printf '\177ELF') || { echo "refuse $name: $target is not an ELF executable" >&2; exit 1; }
 [[ $(stat -c '%u %a' "$target") == "0 755" ]] || { echo "refuse $name: $target is not root 0755" >&2; exit 1; }
 ln -sfn "../runtime/$name/$name" "$root/bin/$name"
}
link_engine omp
# Existing account was provisioned with nobody ownership; account stays uid 997.
chown heimdall-employee:heimdall-employee "$emp_home"
chmod 0700 "$emp_home"
# OMP writes natives, cache, logs and run state under ~/.omp (an old root
# 755 ~/.omp failed every employee OMP turn: "Failed to load pi_natives").
for path in .pi .pi/agent .agents .codex .claude .gemini .gemini/config .heimdall .omp; do
 install -d -o heimdall-employee -g heimdall-employee -m 0700 "$emp_home/$path"
done
link_new() {
 if [[ -e $2 || -L $2 ]]; then [[ $(readlink -f "$2") == "$(readlink -f "$1")" ]]; else ln -s "$1" "$2"; chown -h heimdall-employee:heimdall-employee "$2"; fi
}
for path in .pi/agent/AGENTS.md .codex/AGENTS.md .claude/CLAUDE.md .gemini/GEMINI.md; do link_new "$root/AGENTS.md" "$emp_home/$path"; done
for path in .agents/skills .claude/skills .gemini/config/skills; do link_new "$root/skills" "$emp_home/$path"; done
# Fail now, not in an employee turn: the employee uid must load every runtime.
for path in runtime/node runtime/pi/package.json runtime/pi/dist/main.js runtime/pi/node_modules/jiti/package.json bin/pi; do
 runuser -u heimdall-employee -- test -r "$root/$path" || { echo "employee cannot read $root/$path" >&2; exit 1; }
done
for name in claude codex omp; do
 [[ -e $root/bin/$name ]] || continue
 runuser -u heimdall-employee -- test -x "$root/bin/$name" || { echo "employee cannot run $root/bin/$name" >&2; exit 1; }
done
for path in "$root"/runtime/claude/claude-* "$root"/runtime/codex/codex-* "$root"/runtime/codex/bin/* "$root"/runtime/codex/codex-path/* "$root"/runtime/codex/codex-resources/bwrap; do
 [[ -f $path && -x $path ]] || continue
 runuser -u heimdall-employee -- test -x "$path" || { echo "employee cannot run $path" >&2; exit 1; }
done
if [[ -f $root/runtime/codex/codex-package.json ]]; then
 runuser -u heimdall-employee -- test -r "$root/runtime/codex/codex-package.json" || { echo "employee cannot read $root/runtime/codex/codex-package.json" >&2; exit 1; }
fi
runuser -u heimdall-employee -- test -w "$emp_home/.omp" || { echo "employee cannot write $emp_home/.omp" >&2; exit 1; }
echo 'Employee layout installed. No services reloaded/started. Mount units take effect on reboot.'
