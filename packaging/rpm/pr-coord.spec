# Fedora / RHEL source package for pr-coord.
# Release binaries are built by scripts/distro-packages, which calls this spec
# with prebuilt_binary and unit_tree set, and --target selecting the arch.
# A source rebuild leaves those unset, downloads Source0, and compiles.
#
# Installed paths (keep these in sync with scripts/distro-packages):
#   /usr/bin/pr-coord
#   /usr/share/licenses/pr-coord/LICENSE
#   /usr/share/doc/pr-coord/README.md
#
# Save Source0 as v%%{version}.tar.gz. The archive top directory is
# agent-coord-tools-pr-coordinator-v%%{version}.

Name: pr-coord
Version: %{?pkgver}%{!?pkgver:0.1.0}
Release: 1
Summary: Multi-host pull request landing coordinator
License: MIT
URL: https://github.com/theontho/agent-coord
Packager: Mahyar (Mac) McDonald <theontho@users.noreply.github.com>

# gzip payload: RHEL 8 rpm cannot read zstd packages.
%global _binary_payload w9.gzdio
%global debug_package %{nil}
%global _build_id_links none
%global __os_install_post %{nil}
AutoReqProv: no

%if "%{?prebuilt_binary}" == ""
Source0: https://github.com/theontho/agent-coord/archive/refs/tags/tools/pr-coordinator/v%{version}.tar.gz
BuildRequires: golang
%endif

Requires: git
Suggests: gh

%description
Coordinates pull request landing across machines. Commands that talk to
GitHub use the gh CLI.

%prep
%if "%{?prebuilt_binary}" == ""
%autosetup -n agent-coord-tools-pr-coordinator-v%{version}
%else
echo "Packaging the prebuilt binary"
%endif

%build
if [ -z "%{?prebuilt_binary}" ]; then
  cd tools/pr-coordinator/cmd/pr-coord
  CGO_ENABLED=0 go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X github.com/theontho/agent-coord/tools/pr-coordinator.buildTag=v%{version}" \
    -o pr-coord .
fi

%install
rm -rf %{buildroot}
install -d %{buildroot}/usr/bin
install -d %{buildroot}/usr/share/licenses/%{name}
install -d %{buildroot}/usr/share/doc/%{name}
if [ -n "%{?prebuilt_binary}" ]; then
  install -m 0755 "%{prebuilt_binary}" %{buildroot}/usr/bin/pr-coord
  tree="%{unit_tree}"
else
  install -m 0755 tools/pr-coordinator/cmd/pr-coord/pr-coord %{buildroot}/usr/bin/pr-coord
  tree="."
fi
install -m 0644 "${tree}/LICENSE" %{buildroot}/usr/share/licenses/%{name}/LICENSE
install -m 0644 "${tree}/tools/pr-coordinator/README.md" %{buildroot}/usr/share/doc/%{name}/README.md

%files
%defattr(-,root,root,-)
/usr/bin/pr-coord
/usr/share/licenses/%{name}/LICENSE
/usr/share/doc/%{name}/README.md

%changelog
* Wed Dec 16 2026 Mahyar McDonald <theontho@users.noreply.github.com> - 0.1.0-1
- Module release v0.1.0.
