#!/bin/sh
set -e
PATH="/usr/sbin:/usr/bin:/sbin:/bin"
export PATH

# Only act on package installation/upgrade configuration.
if [ "$1" != "configure" ]; then
  exit 0
fi

# Refresh desktop entries and icon caches (best-effort).
if command -v update-desktop-database >/dev/null 2>&1; then
  update-desktop-database -q /usr/share/applications 2>/dev/null || true
fi
if command -v gtk-update-icon-cache >/dev/null 2>&1; then
  gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor 2>/dev/null || true
fi
