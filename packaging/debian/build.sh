#!/bin/bash
set -euo pipefail

# Build websip-server and package it as a .deb in dist/, for each architecture.
#
# usage: packaging/debian/build.sh VERSION [ARCH...]
#
# The binary is static, so every architecture can be built on any machine and
# the packages install on any release of Debian or Ubuntu that has systemd 247.

cd "$(dirname "$0")/../.."

version=${1:?usage: $0 VERSION [ARCH...]}
shift
arches=("$@")
[ ${#arches[@]} -gt 0 ] || arches=(amd64 arm64 armhf)
name=websip-server

mkdir -p dist
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

for arch in "${arches[@]}"; do
  root=$work/$arch
  doc=$root/usr/share/doc/$name

  goarch=$arch goarm=
  # 6 also runs on the first Raspberry Pis
  [ "$arch" != armhf ] || { goarch=arm; goarm=6; }
  mkdir -p "$root/usr/bin"
  CGO_ENABLED=0 GOOS=linux GOARCH=$goarch GOARM=$goarm \
    go build -trimpath -ldflags "-s -w" -o "$root/usr/bin/$name" .

  # The unit in deploy/ is for an installation by hand, and starts with how to
  # do that.
  install -d "$root/usr/lib/systemd/system"
  sed -e '1,/^$/d' -e "s#/usr/local/bin/#/usr/bin/#" deploy/$name.service \
    > "$root/usr/lib/systemd/system/$name.service"
  grep -q "^ExecStart=/usr/bin/$name " "$root/usr/lib/systemd/system/$name.service"

  install -D -m 0644 packaging/debian/copyright "$doc/copyright"
  install -D -m 0644 packaging/debian/README.Debian "$doc/README.Debian"
  install -d "$doc/examples"
  sed 's/ws\.belfabriek\.app/websip.example.com/g; s#deploy/##' deploy/ws.belfabriek.app.conf \
    > "$doc/examples/apache.conf"
  gzip -9n > "$doc/changelog.gz" <<EOF
$name ($version) unstable; urgency=medium

  * Release $version.

 -- Maurits van der Schee <maurits@vdschee.nl>  $(date -R -d "@$(git log -1 --format=%ct)")
EOF
  chmod -R u=rwX,go=rX "$root"
  # After the chmod: there will be a secret in this one
  install -D -m 0600 deploy/$name.conf "$root/etc/$name.conf"
  chmod 0755 "$root/etc"

  size=$(du -sk "$root" | cut -f1)
  install -d -m 0755 "$root/DEBIAN"
  sed "s/@VERSION@/$version/; s/@ARCH@/$arch/; s/@SIZE@/$size/" \
    packaging/debian/control.in > "$root/DEBIAN/control"
  echo "/etc/$name.conf" > "$root/DEBIAN/conffiles"
  (cd "$root" && find usr -type f -exec md5sum {} + | sort -k2 > DEBIAN/md5sums)
  chmod 0644 "$root"/DEBIAN/*
  install -m 0755 packaging/debian/{postinst,prerm,postrm} "$root/DEBIAN/"

  dpkg-deb --root-owner-group -Zxz --build "$root" "dist/${name}_${version}_$arch.deb"
done
