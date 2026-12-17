#!/usr/bin/env bash
#
# Generate the transport-neutral client code. Corndogs supplies its TCP transport
# and README for each language.
#
# Use this csilgen release so that generation is reproducible. CI installs
# exactly this release from its GitHub release assets (see
# .reactorcide/plugins/plugin_corndogs_jobs.py, _install_csilgen) and fails if
# the committed clients differ. csilgen's own `tools.sh install-all` installs
# the NEWEST release, which can differ from this pin. Check `csilgen --version`
# before generation. To move the pin, change CSILGEN_RELEASE, install that
# release, run this script, and commit the result.
set -euo pipefail

CSILGEN_RELEASE="csilgen/v0.3.3"

# Go is generated separately because the server also uses its service interface.
LANGUAGES=(rust typescript python java csharp c swift kotlin zig ocaml elixir ruby dart)

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "${HERE}/.." && pwd)"
SPEC="${HERE}/corndogs.csil"
OUT="${ROOT}/clients"

if ! command -v csilgen >/dev/null 2>&1; then
  echo "error: csilgen not found on PATH (${CSILGEN_RELEASE} expected)" >&2
  exit 1
fi

version="$(csilgen --version)"
if [[ "$version" != "csilgen ${CSILGEN_RELEASE#csilgen/v}" ]]; then
  echo "error: found $version; install $CSILGEN_RELEASE" >&2
  exit 1
fi

echo "=== validating ${SPEC} ==="
csilgen validate --input "${SPEC}"

# Preserve the Corndogs TCP transports and READMEs when csilgen replaces a package.
declare -A CORNDOGS_CARRIERS
CORNDOGS_CARRIERS[python]="corndogs/transport.py corndogs/transport_async.py README.md"
CORNDOGS_CARRIERS[typescript]="transport.ts README.md package.json"
CORNDOGS_CARRIERS[rust]="src/transport.rs src/tls.rs README.md src/lib.rs Cargo.toml tests/common/mod.rs tests/cluster.rs tests/timeouts.rs tests/tls.rs"
CORNDOGS_CARRIERS[csharp]="Transport.cs TransportAsync.cs README.md"
CORNDOGS_CARRIERS[dart]="lib/transport.dart README.md"
CORNDOGS_CARRIERS[java]="src/main/java/csilgen/generated/TcpTransport.java README.md"
CORNDOGS_CARRIERS[kotlin]="src/main/kotlin/community/catalyst/csilgen/generated/TcpTransport.kt README.md"
CORNDOGS_CARRIERS[ruby]="lib/transport.rb README.md"
CORNDOGS_CARRIERS[elixir]="mix.exs lib/transport.ex README.md"
CORNDOGS_CARRIERS[c]="corndogs_tls.h transport.h transport.c README.md"
CORNDOGS_CARRIERS[zig]="transport.zig README.md"
CORNDOGS_CARRIERS[ocaml]="lib/tls_stubs.c lib/transport.ml README.md lib/dune"
CORNDOGS_CARRIERS[swift]="Package.swift Sources/PeerTLS/peer.c Sources/Corndogs/Transport.swift README.md"
# These files also contain the changes that expose their TCP transports.

for lang in "${LANGUAGES[@]}"; do
  echo "=== package ${lang}-client -> clients/${lang} ==="
  bak="$(mktemp -d)"
  for f in ${CORNDOGS_CARRIERS[$lang]:-}; do
    if [ -f "${OUT}/${lang}/${f}" ]; then
      mkdir -p "$(dirname "${bak}/${f}")"
      cp "${OUT}/${lang}/${f}" "${bak}/${f}"
    fi
  done
  rm -rf "${OUT:?}/${lang}"
  mkdir -p "${OUT}/${lang}"
  csilgen generate --input "${SPEC}" --target "${lang}-client" --output "${OUT}/${lang}"
  for f in ${CORNDOGS_CARRIERS[$lang]:-}; do
    if [ -f "${bak}/${f}" ]; then
      mkdir -p "$(dirname "${OUT}/${lang}/${f}")"
      cp "${bak}/${f}" "${OUT}/${lang}/${f}"
    fi
  done
  rm -rf "${bak}"
done

# Keep each native package self-contained.
for target in zig ocaml/lib swift/Sources/PeerTLS/include; do
  mkdir -p "${OUT}/$target"
  cp "${OUT}/c/corndogs_tls.h" "${OUT}/$target/"
done

# The server imports the generated Go module through a local replace directive.
GO_LIB="${OUT}/corndogs"
echo "=== package go (all surfaces) -> clients/corndogs ==="
mkdir -p "${GO_LIB}"
rm -f "${GO_LIB}"/*.gen.go "${GO_LIB}/go.mod" "${GO_LIB}/genquickstart.md"
csilgen generate --input "${SPEC}" --target go --output "${GO_LIB}"

echo "=== done; every client packaged under ${OUT}/ (Go module at ${GO_LIB}) ==="
