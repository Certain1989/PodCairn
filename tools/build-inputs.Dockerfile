# SPDX-License-Identifier: MIT
# Inert image transport for a previously verified build-input archive.
# This image contains data only and has no command or entrypoint.
FROM scratch
ADD podcairn-build-inputs.tar /
