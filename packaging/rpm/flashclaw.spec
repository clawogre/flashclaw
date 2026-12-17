%global debug_package %{nil}
# Fedora strips the leading dot before matching this exclusion.
# Leave source snapshot scripts byte-for-byte unchanged.
%global __brp_mangle_shebangs_exclude_from ^%{_datadir}/flashclaw/source/

Name:           flashclaw
Version:        %{flashclaw_version}
Release:        1
Summary:        Telegram personal assistant
License:        LicenseRef-NotDeclared
Source0:        flashclaw
Source1:        flashclaw.service
Source2:        init-workspace.sh
Source3:        flashclaw.yaml.example
Source4:        DEFAULT.md
Source5:        THIRD_PARTY_NOTICES.txt
Source6:        source.tar
Source7:        source.commit
Source8:        preflight.sh
%if 0%{?flashclaw_has_changelog}
Source9:        changelog.tar
%endif
Requires(pre):  coreutils, gzip, systemd
BuildRequires:  systemd-rpm-macros
Requires:       bash
Requires:       systemd
Requires(post): coreutils

%description
FlashClaw is a lightweight Telegram assistant with Codex OAuth or
OpenAI-compatible model backends and SQLite conversation history.

%install
install -D -m 0755 "%{SOURCE0}" "%{buildroot}%{_bindir}/flashclaw"
install -D -m 0644 "%{SOURCE1}" "%{buildroot}%{_unitdir}/flashclaw.service"
install -D -m 0755 "%{SOURCE2}" "%{buildroot}%{_libexecdir}/flashclaw/init-workspace"
install -D -m 0644 "%{SOURCE3}" "%{buildroot}%{_datadir}/flashclaw/templates/flashclaw.yaml.example"
install -D -m 0644 "%{SOURCE4}" "%{buildroot}%{_datadir}/flashclaw/templates/DEFAULT.md"
install -D -m 0644 "%{SOURCE5}" "%{buildroot}%{_licensedir}/%{name}/THIRD_PARTY_NOTICES.txt"

install -D -m 0644 "%{SOURCE7}" "%{buildroot}%{_datadir}/flashclaw/source.commit"
install -d -m 0755 "%{buildroot}%{_datadir}/flashclaw/source"
tar -xf "%{SOURCE6}" -C "%{buildroot}%{_datadir}/flashclaw/source"
%if 0%{?flashclaw_has_changelog}
install -d -m 0755 "%{buildroot}%{_datadir}/flashclaw/changelog"
tar -xf "%{SOURCE9}" -C "%{buildroot}%{_datadir}/flashclaw/changelog"
%endif

%pre -f %{SOURCE8}

%post
# Do not preset, enable or start this service on install. The owner supplies
# real configuration manually. Also support a binary-only package upgrade
# when no installation directory exists yet.
if [ "$1" -eq 1 ] || { [ ! -e /root/flashclaw ] && [ ! -L /root/flashclaw ]; }; then
    %{_libexecdir}/flashclaw/init-workspace /root/flashclaw %{_datadir}/flashclaw/templates || exit $?
fi

%posttrans
if [ -d /run/systemd/system ]; then
    %{_bindir}/systemctl daemon-reload || exit $?
    if [ "$1" -gt 1 ]; then
        %{_bindir}/systemctl try-restart flashclaw.service || exit $?
    fi
fi

%preun
%systemd_preun flashclaw.service

%files
%license %{_licensedir}/%{name}/THIRD_PARTY_NOTICES.txt
%{_bindir}/flashclaw
%{_unitdir}/flashclaw.service
%dir %{_libexecdir}/flashclaw
%{_libexecdir}/flashclaw/init-workspace
%dir %{_datadir}/flashclaw
%dir %{_datadir}/flashclaw/templates
%{_datadir}/flashclaw/templates/flashclaw.yaml.example
%{_datadir}/flashclaw/templates/DEFAULT.md
%{_datadir}/flashclaw/source
%{_datadir}/flashclaw/source.commit
%if 0%{?flashclaw_has_changelog}
%{_datadir}/flashclaw/changelog
%endif
