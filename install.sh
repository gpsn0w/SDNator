#!/bin/sh
# SDSaver installer for macOS and Linux.
#   curl -fsSL https://raw.githubusercontent.com/gpsn0w/SDSaver/main/install.sh | sh
set -eu

REPO="gpsn0w/SDSaver"
VERSION="${SDSAVER_VERSION:-latest}"

say()  { printf '\033[36m==>\033[0m %s\n' "$1"; }
die()  { printf '\033[31mГрешка:\033[0m %s\n' "$1" >&2; exit 1; }

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux)  os=linux ;;
  *) die "тази система не се поддържа ($(uname -s)) — за Windows: irm https://raw.githubusercontent.com/$REPO/main/install.ps1 | iex" ;;
esac
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) die "този процесор не се поддържа ($(uname -m))" ;;
esac

asset="sdsaver-$os-$arch"
if [ "$VERSION" = latest ]; then
  url="https://github.com/$REPO/releases/latest/download/$asset"
else
  url="https://github.com/$REPO/releases/download/$VERSION/$asset"
fi

tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT
say "Свалям $asset"
if command -v curl >/dev/null 2>&1; then
  curl -fL --progress-bar "$url" -o "$tmp" || die "свалянето не успя ($url)"
else
  wget -q --show-progress "$url" -O "$tmp" || die "свалянето не успя ($url)"
fi
chmod +x "$tmp"

# Prefer a system-wide location so `sudo sdsaver` finds it.
dest=/usr/local/bin
if [ ! -d "$dest" ]; then
  if [ "$(id -u)" -eq 0 ]; then
    mkdir -p "$dest"
  else
    sudo mkdir -p "$dest" 2>/dev/null || true
  fi
fi
if [ -d "$dest" ] && [ -w "$dest" ]; then
  mv "$tmp" "$dest/sdsaver"
elif command -v sudo >/dev/null 2>&1; then
  say "Инсталирам в $dest (може да поиска паролата ти)"
  sudo mv "$tmp" "$dest/sdsaver"
else
  dest="$HOME/.local/bin"
  mkdir -p "$dest"
  mv "$tmp" "$dest/sdsaver"
  case ":$PATH:" in *":$dest:"*) ;; *) say "Добави $dest към PATH" ;; esac
fi
trap - EXIT
# The program was called sdnator before v0.4.0.
if [ -f "$dest/sdnator" ]; then
  rm -f "$dest/sdnator" 2>/dev/null || sudo rm -f "$dest/sdnator" || true
fi
[ "$os" = darwin ] && xattr -d com.apple.quarantine "$dest/sdsaver" 2>/dev/null || true

printf '\n\033[32m✔ SDSaver %s е инсталиран в %s/sdsaver\033[0m\n\n' "$("$dest/sdsaver" version 2>/dev/null || echo)" "$dest"
printf 'Сложи картата и пусни:\n\n    \033[1msudo sdsaver\033[0m\n\n'
