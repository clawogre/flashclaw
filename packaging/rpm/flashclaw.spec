%global debug_package %{nil}

Name:           flashclaw
Version:        %{flashclaw_version}
Release:        1
Summary:        Telegram personal assistant
License:        LicenseRef-NotDeclared
Source0:        flashclaw
Requires:       bash

%description
FlashClaw is a lightweight Telegram assistant with Codex OAuth or
OpenAI-compatible model backends and SQLite conversation history.

%install
install -D -m 0755 "%{SOURCE0}" "%{buildroot}%{_bindir}/flashclaw"

%files
%{_bindir}/flashclaw
