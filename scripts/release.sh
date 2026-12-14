#!/bin/bash
set -euo pipefail

# Publish a new release: test, build the Debian packages and attach them to a
# github release.
#
# usage: scripts/release.sh [major|minor|build|X.Y.Z] [--dry-run]
#
# The version comes from the latest git tag. A dry run tests and builds, and
# publishes nothing.
#
# Needs: go, node, dpkg-deb and gh, logged in.

# Run from the root of the repository, whatever the current directory is
cd "$(dirname "$0")/.."

step=build
dryRun=0
for arg in "$@"; do
  case $arg in
    major|minor|build) step=$arg ;;
    --dry-run) dryRun=1 ;;
    *)
      if [[ $arg =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        step=$arg
      else
        echo "usage: $0 [major|minor|build|X.Y.Z] [--dry-run]"
        exit 1
      fi
      ;;
  esac
done

for tool in go node dpkg-deb gh; do
  command -v $tool >/dev/null || { echo "$tool not found"; exit 1; }
done
gh auth status >/dev/null 2>&1 || { echo "gh is not logged in, run 'gh auth login'"; exit 1; }

# Releases are cut from main, from a clean tree, so that the packages are built
# from the commit that is tagged. Untracked files count: the toolchain would
# record the build as modified.
branch=$(git rev-parse --abbrev-ref HEAD)
if [ "$branch" != "main" ]; then
  echo "on branch '$branch', a release is made from 'main'"
  exit 1
fi
if [ -n "$(git status --porcelain)" ]; then
  echo "there are uncommitted changes"
  git status --short
  exit 1
fi
git fetch --tags --quiet origin
if ! git merge-base --is-ancestor origin/main HEAD; then
  echo "origin/main has commits that are not here, pull first"
  exit 1
fi

latestTag=$(git tag --list 'v*' --sort=-v:refname | head -1)
if [[ $step =~ ^[0-9] ]]; then
  newVersion=$step
elif [ -z "$latestTag" ]; then
  echo "no tags yet, say which version the first release is: $0 X.Y.Z"
  exit 1
else
  IFS=. read -r major minor build <<<"${latestTag#v}"
  case $step in
    major) newVersion=$((major+1)).0.0 ;;
    minor) newVersion=$major.$((minor+1)).0 ;;
    build) newVersion=$major.$minor.$((build+1)) ;;
  esac
fi
newTag=v$newVersion
if git rev-parse -q --verify "refs/tags/$newTag" >/dev/null; then
  echo "tag $newTag already exists"
  exit 1
fi
echo "releasing ${latestTag:-nothing yet} -> $newTag"

go vet ./...
go test ./...
node --test messenger_test.mjs telephony_test.js playback_test.js

rm -rf dist
packaging/debian/build.sh "$newVersion"
(cd dist && sha256sum -- *.deb > SHA256SUMS)
ls -l dist

if [ "$dryRun" = 1 ]; then
  echo "dry run, so $newTag is not tagged and not published"
  exit 0
fi

git tag -a "$newTag" -m "$newTag"
git push origin main "$newTag"
gh release create "$newTag" dist/*.deb dist/SHA256SUMS \
  --title "websip-server $newVersion" --verify-tag --generate-notes
