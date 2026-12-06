#!/bin/bash
set -euo pipefail
find . -type f -name '*.go' -not -exec grep -q SPDX-License-Identifier {} \; -print0 | xargs -rt0 sed -i -e '1i // Copyright 2026 UNO-SOFT Ltd.\n//\n// SPDX-License-Identifier: AGPL-3.0\n'
