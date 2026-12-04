#!/bin/bash
# Shared Bash include for the release scripts.

# Unanchored version grammar. Captures year, month, and sequence in that order.
release_version_pattern() {
    printf '%s' '([0-9]{2})\.(0?[1-9]|1[0-2])\.([1-9][0-9]*)'
}
