#!/usr/bin/env bash

# ./scripts/bump-version.sh <new version>
# eg ./scripts/bump-version.sh "2.25.0"
#
# Syncs the version from package.json (managed by changesets) to version.go and the nested modules.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

NEW_VERSION="$1"

sed -i.bak -E "s/^const Version = \"[^\"]*\"/const Version = \"${NEW_VERSION}\"/" version.go
rm version.go.bak
grep -q "^const Version = \"${NEW_VERSION}\"" version.go || {
    echo "version.go was not updated to ${NEW_VERSION}" >&2
    exit 1
}

# The nested modules import the core module and are tagged at its version, so each must require that
# exact core release.
for MODULE in otel posthogmcpsdk posthogmcpgo; do
    (cd "$MODULE" && go mod edit "-require=github.com/posthog/posthog-go/v2@v${NEW_VERSION}")
done
