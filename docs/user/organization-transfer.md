# Planned organization transfer

Audplexus plans to move its GitHub repository to the `audplexus` organization
after the 0.8.0 release. No action is needed now; keep using
`ghcr.io/mstrhakr/audplexus` until the new image is announced and verified.
Your configuration, database, and audiobook files do not need to be moved.

The planned new image address is `ghcr.io/audplexus/audplexus`. The intention
is to publish 0.9.0 to both addresses if permissions allow, then retire updates
to the old address in 0.10.0. Dual publishing and its timing are not yet
verified. If it is not possible, the old image may stop receiving updates
earlier; watch the release notes for confirmed instructions.

When the new image is available, update the image name in your Docker Compose
file, container configuration, or Unraid template as instructed in the release
notes. Keep your existing volume mappings and configuration. Old image tags do
not redirect to the new address.
