# Website

This website is built using [Docusaurus 2](https://docusaurus.io/), a modern static website generator.

## Development

When adding a new doc, make sure to add it to `/site/sidebars.js` to display it in the sidebar.

> Prerequisite: [Docker](https://docs.docker.com/engine/install/)

To test your changes, run `make docs` from the root directory to spin up local webserver and view changes with hot reload.

## Dependency security

The `websocket-driver` override requires version 0.8.3 or newer to address
CVE-2026-140000 through CVE-2026-140005, CVE-2026-144302, and CVE-2026-144303
in the development server's transitive dependencies. Keep the override until
the upstream dependency chain requires a patched version.

After updating dependencies, run `npm ls websocket-driver --all` and `npm run build`
from this directory.
