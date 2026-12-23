#
# spec file for package svmm-agent
#
# Copyright (c) 2026 the SVMM authors
# Licensed under the Apache License, Version 2.0.
#

# UsrEtc: the defaults of the package are in /usr/etc, the administrator's settings in /etc.
%{!?_distconfdir:%global _distconfdir %{_prefix}/etc}

Name:           svmm-agent
Version:        0.9.0
Release:        0
Summary:        SVMM agent for libvirt hosts
License:        Apache-2.0
URL:            https://github.com/virtmm/svmm-agent
Source0:        %{name}-%{version}.tar.gz
# Go modules, made by the go_modules service (see packaging/_service); OBS builds have no network.
Source1:        vendor.tar.gz
BuildRequires:  golang(API) >= 1.26
BuildRequires:  pkgconfig(libvirt)
BuildRequires:  gcc
# the snapshot tests run qemu-img in %%check
BuildRequires:  qemu-tools
BuildRequires:  systemd-rpm-macros
%{?systemd_requires}
Recommends:     vhostmd
# libvirt itself is the thing being managed: the host chooses the daemon (monolithic or modular).
# The library (libvirt-libs) comes from the link, so rpm adds it by itself.
# qemu-img: clone, external snapshots, deleting snapshot files and the download check run it.
Requires:       qemu-img

%description
The SVMM agent runs on a compute node. It talks to the local libvirt, reports the
host, its virtual machines and their changes to the SVMM server over gRPC (mutual
TLS), and carries out the server's commands.

%prep
%autosetup -p1
tar xzf %{SOURCE1}

%build
export CGO_ENABLED=1
# -s -w: no symbol table or DWARF (rpmlint: unstripped-binary-or-object); panics still have stack traces.
go build -mod=vendor -buildmode=pie \
  -ldflags "-s -w -X github.com/virtmm/svmm-agent/internal/agent.Version=%{version}" \
  -o svmm-agent ./cmd/svmm-agent

%check
go test -mod=vendor ./...

%install
install -D -m 0755 svmm-agent %{buildroot}%{_bindir}/svmm-agent
install -D -m 0644 packaging/svmm-agent.service %{buildroot}%{_unitdir}/svmm-agent.service
install -D -m 0644 packaging/agent.conf %{buildroot}%{_distconfdir}/svmm-agent/agent.conf
install -d -m 0755 %{buildroot}%{_sysconfdir}/svmm-agent
install -d -m 0750 %{buildroot}%{_sysconfdir}/svmm-agent/pki
# Where storage pools are made: <root>/<name>. QEMU (uid 107) must be able to walk to them.
install -d -m 0755 %{buildroot}%{_sharedstatedir}/svmm-agent
install -d -m 0755 %{buildroot}%{_sharedstatedir}/svmm-agent/pools

%pre
%service_add_pre svmm-agent.service

%post
%service_add_post svmm-agent.service

%preun
%service_del_preun svmm-agent.service

%postun
%service_del_postun svmm-agent.service

%files
%license LICENSE
%doc README.md
%{_bindir}/svmm-agent
%{_unitdir}/svmm-agent.service
%dir %{_sysconfdir}/svmm-agent
%dir %{_distconfdir}/svmm-agent
%{_distconfdir}/svmm-agent/agent.conf
# Yours, if you made one; an earlier version's file stays where it is.
%ghost %config(noreplace) %attr(0640,root,root) %{_sysconfdir}/svmm-agent/agent.conf
%dir %attr(0750,root,root) %{_sysconfdir}/svmm-agent/pki
%dir %attr(0755,root,root) %{_sharedstatedir}/svmm-agent
%dir %attr(0755,root,root) %{_sharedstatedir}/svmm-agent/pools

%changelog
