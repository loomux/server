### Security

- The agent image pins its global npm to 11.21.3 (LOOM-346): the base
  image's npm 10.9.9 bundled cross-spawn 7.0.6 (CVE-2026-137199), which
  failed the image's Trivy scan; npm 11.21.3 bundles no cross-spawn.
