# Fedora / RHEL source package for agent-coord.
# Release binaries are built by scripts/distro-packages, which calls this spec
# with prebuilt_binary and unit_tree set, and --target selecting the arch.
# A source rebuild leaves those unset, downloads Source0, and compiles.
#
# Installed paths (keep these in sync with scripts/distro-packages):
#   /usr/bin/agent-coord
#   /usr/lib/systemd/user/agent-coord.service
#   /usr/lib/systemd/user/agents.slice
#   /usr/lib/systemd/user/leases.slice
#   /usr/share/licenses/agent-coord/LICENSE
#   /usr/share/doc/agent-coord/README.md
#
# Save Source0 as v%%{version}.tar.gz. The archive top directory is
# agent-coord-tools-agent-coord-v%%{version}.

Name: agent-coord
Version: %{?pkgver}%{!?pkgver:0.1.1}
Release: 1
Summary: Share CPU, RAM, disk and locks between AI coding agents
License: MIT
URL: https://github.com/theontho/agent-coord
Packager: Mahyar (Mac) McDonald <theontho@users.noreply.github.com>

# Paths are /usr, not %%{_prefix}. A packager whose rpm macros point at
# another prefix (Homebrew's rpm) must still install into the system locations.
# gzip payload: RHEL 8 rpm cannot read zstd packages.
%global _binary_payload w9.gzdio
%global debug_package %{nil}
%global _build_id_links none
%global __os_install_post %{nil}
AutoReqProv: no

%if "%{?prebuilt_binary}" == ""
# Basename of this URL is v%%{version}.tar.gz.
Source0: https://github.com/theontho/agent-coord/archive/refs/tags/tools/agent-coord/v%{version}.tar.gz
BuildRequires: golang
%endif

Requires: systemd
Requires(post): systemd
Requires(preun): systemd
Requires(postun): systemd

%description
Per-user service that shares a computer's CPU, RAM and disk between AI
coding agents. Installs agent-coord.service plus agents.slice and
leases.slice. The slice units hold the RAM ceilings.

%prep
%if "%{?prebuilt_binary}" == ""
%autosetup -n agent-coord-tools-agent-coord-v%{version}
%else
echo "Packaging the prebuilt binary"
%endif

%build
if [ -z "%{?prebuilt_binary}" ]; then
  cd tools/agent-coord
  CGO_ENABLED=0 go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.buildTag=v%{version}" -o agent-coord .
fi

%install
rm -rf %{buildroot}
install -d %{buildroot}/usr/bin
install -d %{buildroot}/usr/lib/systemd/user
install -d %{buildroot}/usr/share/licenses/%{name}
install -d %{buildroot}/usr/share/doc/%{name}
if [ -n "%{?prebuilt_binary}" ]; then
  install -m 0755 "%{prebuilt_binary}" %{buildroot}/usr/bin/agent-coord
  tree="%{unit_tree}"
else
  install -m 0755 tools/agent-coord/agent-coord %{buildroot}/usr/bin/agent-coord
  tree="."
fi
install -m 0644 "${tree}/tools/agent-coord/agents.slice" %{buildroot}/usr/lib/systemd/user/agents.slice
install -m 0644 "${tree}/tools/agent-coord/leases.slice" %{buildroot}/usr/lib/systemd/user/leases.slice
sed -e 's|{{BIN_DIR}}|/usr/bin|' \
    -e 's|^Documentation=.*|Documentation=https://github.com/theontho/agent-coord/blob/main/tools/agent-coord/README.md|' \
    "${tree}/tools/agent-coord/agent-coord.service" > %{buildroot}/usr/lib/systemd/user/agent-coord.service
chmod 0644 %{buildroot}/usr/lib/systemd/user/agent-coord.service
install -m 0644 "${tree}/LICENSE" %{buildroot}/usr/share/licenses/%{name}/LICENSE
install -m 0644 "${tree}/tools/agent-coord/README.md" %{buildroot}/usr/share/doc/%{name}/README.md

%post
if command -v systemctl >/dev/null 2>&1; then
  systemctl --global daemon-reload >/dev/null 2>&1 || :
fi

%preun
if [ "$1" -eq 0 ] && command -v systemctl >/dev/null 2>&1; then
  systemctl --global disable agent-coord.service >/dev/null 2>&1 || :
fi

%postun
if command -v systemctl >/dev/null 2>&1; then
  systemctl --global daemon-reload >/dev/null 2>&1 || :
fi

%files
%defattr(-,root,root,-)
/usr/bin/agent-coord
/usr/lib/systemd/user/agent-coord.service
/usr/lib/systemd/user/agents.slice
/usr/lib/systemd/user/leases.slice
/usr/share/licenses/%{name}/LICENSE
/usr/share/doc/%{name}/README.md

%changelog
* Wed Dec 16 2026 Mahyar McDonald <theontho@users.noreply.github.com> - 0.1.1-1
- Module release v0.1.1.
