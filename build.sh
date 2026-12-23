#!/usr/bin/env bash
# MediaBridge fpk 一键构建（Git Bash / Linux / macOS）
# 用法: ./build.sh
set -euo pipefail

ROOT="$(cd "$(dirname "$0")" && pwd)"
FPK="$ROOT/fpk"
TOOL="$ROOT/.toolchain"
STAGE="$ROOT/.stage"
OUT="$ROOT/mediabridge_1.4.0_x86.fpk"
NATMAP_TAG="20261109"
GO_VER="1.27.5"

case "$(uname -s)" in
  MINGW*|MSYS*|CYGWIN*) CURL_EXTRA="--ssl-no-revoke" ;;
  *) CURL_EXTRA="" ;;
esac

echo "==> 1/6 准备 Go 工具链"
# The toolchain dir must exist even when Go comes from PATH (GitHub Actions
# setup-go), otherwise the natmap download below fails with curl (23).
mkdir -p "$TOOL"
GO_BIN=""
if [ -x "$TOOL/go/bin/go" ]; then
  GO_BIN="$TOOL/go/bin/go"
elif command -v go >/dev/null 2>&1; then
  GO_BIN="$(command -v go)"
else
  echo "    下载 Go $GO_VER ..."
  curl -sS -L $CURL_EXTRA -o "$TOOL/go.zip" "https://dl.google.com/go/go${GO_VER}.windows-amd64.zip"
  ( cd "$TOOL" && python -c "import zipfile;zipfile.ZipFile('go.zip').extractall('.')" )
  GO_BIN="$TOOL/go/bin/go"
fi
"$GO_BIN" version

echo "==> 2/6 准备 natmap 二进制"
if [ ! -f "$TOOL/natmap-linux-x86_64" ]; then
  curl -sS -L $CURL_EXTRA -o "$TOOL/natmap-linux-x86_64" \
    "https://github.com/heiher/natmap/releases/download/${NATMAP_TAG}/natmap-linux-x86_64"
fi

echo "==> 3/6 组装 app/ (bin + ui)"
# Source checkouts store the two icons as base64 text so the build stays
# reproducible on GitHub Actions (binary files are build artifacts here).
for icon in ICON.PNG ICON_256.PNG; do
  if [ ! -f "$FPK/$icon" ] && [ -f "$FPK/$icon.b64" ]; then
    base64 -d "$FPK/$icon.b64" > "$FPK/$icon"
  fi
done
mkdir -p "$FPK/app/bin" "$FPK/app/ui/images"
cp "$TOOL/natmap-linux-x86_64" "$FPK/app/bin/natmap"
cp "$ROOT/src/ui/index.html" "$ROOT/src/ui/app.js" "$ROOT/src/ui/style.css" "$FPK/app/ui/"
cp "$FPK/ICON.PNG" "$FPK/app/ui/images/icon_64.png"
cp "$FPK/ICON_256.PNG" "$FPK/app/ui/images/icon_256.png"

echo "==> 4/6 交叉编译 Linux amd64 主程序"
( cd "$ROOT/src"
  export GOROOT="$(dirname "$(dirname "$GO_BIN")")"
  export PATH="$GOROOT/bin:$PATH"
  export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
  export GOSUMDB=off
  go mod tidy
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$FPK/app/bin/mediabridge" .
)
chmod +x "$FPK/app/bin/mediabridge" "$FPK/app/bin/natmap" "$FPK"/cmd/* || true

echo "==> 5/6 校验包结构"
for f in manifest config/privilege config/resource ICON.PNG ICON_256.PNG app app/ui app/ui/config cmd wizard; do
  [ -e "$FPK/$f" ] || { echo "缺少 $f"; exit 1; }
done
for f in install_init install_callback uninstall_init uninstall_callback upgrade_init upgrade_callback config_init config_callback main; do
  [ -x "$FPK/cmd/$f" ] || { echo "缺少或不可执行: cmd/$f"; exit 1; }
done
( cd "$FPK/wizard"
  for f in install config upgrade uninstall; do
    python -c "import json,sys;json.load(open(sys.argv[1],encoding='utf-8'))" "$f"
  done )
( cd "$FPK/config" && python -c "import json;json.load(open('privilege',encoding='utf-8'));json.load(open('resource',encoding='utf-8'))" )
( cd "$FPK/app/ui" && python -c "import json;d=json.load(open('config',encoding='utf-8'));assert 'mediabridge.main' in d['.url']" )

echo "==> 6/6 打包 .fpk"
rm -rf "$STAGE"; mkdir -p "$STAGE"
cp "$FPK/manifest" "$FPK/ICON.PNG" "$FPK/ICON_256.PNG" "$STAGE/"
cp -r "$FPK/cmd" "$FPK/config" "$FPK/wizard" "$STAGE/"
tar -czf "$STAGE/app.tgz" -C "$FPK/app" bin ui
# manifest.checksum = MD5 of app.tgz bytes (fnpack 1.2.3 container contract)
( cd "$STAGE" && python - manifest app.tgz <<'PY'
import hashlib, sys
m, t = sys.argv[1], sys.argv[2]
md5 = hashlib.md5(open(t, 'rb').read()).hexdigest()
lines = [l for l in open(m, encoding='utf-8').read().splitlines() if not l.startswith('checksum')]
lines.append('checksum             = ' + md5)
open(m, 'w', encoding='utf-8', newline='\n').write('\n'.join(lines) + '\n')
print('checksum:', md5)
PY
)
tar -czf "$OUT" -C "$STAGE" manifest cmd config wizard ICON.PNG ICON_256.PNG app.tgz
echo "完成: $OUT  ($(du -h "$OUT" | cut -f1))"
echo "包内容:"; tar tzf "$OUT" | head -25
