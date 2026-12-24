#!/usr/bin/env bash
# Publish a release built by build-release.sh, then trim old releases.
#
#   release/publish-release.sh DIR BUCKET [KEEP]
#
# Uploads releases/<name>/{bonanza.tar.gz,bonanza.tar.gz.sha256,
# bonanza_bazel-linux-amd64}, then points releases/current at <name>
# (one small object holding the name, written last). Hosts read it at
# boot. Afterwards deletes all but the KEEP (default 5) newest releases,
# never the one releases/current names. releases/ has no lifecycle
# rule, because the current release can be older than any expiry.
#
# Needs AWS credentials that may write releases/ (the release role in
# GitHub Actions, or an admin).
set -euo pipefail
[ $# -ge 2 ] || { echo "usage: $0 DIR BUCKET [KEEP]" >&2; exit 2; }
dir=$1
bucket=$2
keep=${3:-5}
name=$(tr -d '[:space:]' <"$dir/NAME")
case $name in *[!0-9A-Za-z._-]*|'') echo "bad release name: $name" >&2; exit 1 ;; esac
# sha256sum on Linux, shasum on macOS (bash 3.2 and BSD tools work too).
if command -v sha256sum >/dev/null 2>&1; then
  (cd "$dir" && sha256sum --check --strict --quiet bonanza.tar.gz.sha256)
else
  (cd "$dir" && shasum -a 256 -c -s bonanza.tar.gz.sha256)
fi

for f in bonanza.tar.gz bonanza.tar.gz.sha256 bonanza_bazel-linux-amd64; do
  aws s3 cp --only-show-errors "$dir/$f" "s3://$bucket/releases/$name/$f"
done
printf '%s\n' "$name" | aws s3 cp --only-show-errors - "s3://$bucket/releases/current"
echo "published releases/$name and pointed releases/current at it"

# Retention: newest first by the upload time of each release's tarball.
names=$(
  aws s3api list-objects-v2 --bucket "$bucket" --prefix releases/ \
    --query "Contents[?ends_with(Key, '/bonanza.tar.gz')].[LastModified, Key]" --output text |
    sort -r | awk '{ print $2 }' | cut -d/ -f2
)
i=0
for n in $names; do
  [ -n "$n" ] && [ "$n" != None ] || continue
  i=$((i + 1))
  if [ "$i" -le "$keep" ] || [ "$n" = "$name" ]; then
    continue
  fi
  echo "deleting old release $n"
  aws s3 rm --only-show-errors --recursive "s3://$bucket/releases/$n/"
done
