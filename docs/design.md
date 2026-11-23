# Design summary

Full design doc: https://claude.ai/artifact/2CEsNUgWmCnB56NQzjuHbh

## Thesis

Existing IDPs (Backstage, Port, Cortex, OpsLevel) are portals built for humans with MCP bolted on. Feanor inverts that: the MCP server is the product, and any UI is a thin client of the same tools.

## v1 scope

| In v1 | Later |
| --- | --- |
| List and search the org's projects | Operational actions (restart, scale, provision databases) |
| Create a project from a standard template | Approvals and a policy engine (lean: Cedar + CEL) |
| Browse templates and versions | Scorecards and campaigns |
| Find projects on old template versions, open upgrade PRs | Incidents, on-call, cloud resources |

Distribution: open source, installed by each organisation on its own Kubernetes cluster (Helm chart published as OCI). Primary user: the developer starting a project.

## Principles

1. MCP is the product API.
2. Derive, don't declare: facts come from systems of record, each with provenance.
3. Intent-level tools, not CRUD.
4. Preview before create.
5. Package everything reusable as signed OCI artifacts; Postgres holds only what the system observes or records.
6. Templates are versioned products: every project records the template version it came from.
7. Degrade gracefully: every rich UI also returns useful text and structured content.

## Build plan

1. Templates and a thin catalog (this scaffold).
2. Discovery of existing repos; claims model; curator agent.
3. Drift and upgrades.
4. MCP Apps UI and a small console.
5. Later: operational actions, policy, scorecards. Auth arrives before anything is exposed beyond a trusted network.
