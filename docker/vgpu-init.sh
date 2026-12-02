#!/bin/sh
# Install hook files without truncating libraries mapped by running containers.
set -u

src=/k8s-vgpu/lib/nvidia
dst=${HOOK_PATH:-/usr/local/vgpu}
tmp=

fail() { echo "vgpu hook install: ERROR: $*" >&2; exit 1; }
cleanup() { [ -z "$tmp" ] || rm -f -- "$tmp"; }
trap cleanup 0
trap 'exit 1' HUP INT TERM

[ -d "$src" ] || fail "source directory missing: $src"
for name in libvgpu.so ld.so.preload; do
  [ -f "$src/$name" ] && [ -r "$src/$name" ] || fail "required file missing or unreadable: $src/$name"
done
mkdir -p -- "$dst" || fail "cannot create destination: $dst"

for cmd in cmp flock mktemp; do
  command -v "$cmd" >/dev/null 2>&1 || fail "$cmd not found"
done

# Serialize cooperating installers on this hostPath. Never unlink the lock
# file: doing so could allow different installers to lock different inodes.
# Older installers do not take this lock and must be stopped before upgrading.
exec 9>>"$dst/.vgpu-init.lock" || fail "cannot open installer lock in $dst"
flock -w 60 9 || fail "cannot acquire installer lock in $dst within 60 seconds"

# Only this lock-aware installer uses this prefix. Clean up files left by an
# interrupted run while holding the lock; older temporary names are untouched.
for stale in "$dst"/.vgpu-init.tmp.??????????; do
  [ -e "$stale" ] || [ -L "$stale" ] || continue
  rm -f -- "$stale" || fail "cannot remove stale temporary file: $stale"
done

for s in "$src"/*; do
  [ -f "$s" ] || continue
  d=$dst/${s##*/}
  [ ! -L "$d" ] || fail "destination is a symlink: $d"
  if [ -e "$d" ]; then
    [ -f "$d" ] || fail "destination is not a regular file: $d"
    if cmp -s -- "$s" "$d"; then
      echo "vgpu hook install: unchanged: $d"
      continue
    else
      status=$?
      [ "$status" -eq 1 ] || fail "cannot compare: $s and $d"
    fi
  fi

  # Use a unique temporary inode and publish it with one same-filesystem rename.
  tmp=$(mktemp "$dst/.vgpu-init.tmp.XXXXXXXXXX") || fail "cannot create temporary file in $dst"
  cp -p -- "$s" "$tmp" || fail "cannot copy: $s"
  mv -fT -- "$tmp" "$d" || fail "cannot replace: $d"
  tmp=
  echo "vgpu hook install: updated: $d"
done
