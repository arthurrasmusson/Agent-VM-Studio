# NVIDIA-Labs Open Computer Agent (NOCA) implementation documentation

These guides describe the code in this repository. The host CLI, sandbox agent, and target controllers have distinct configuration, credentials, and lifecycles.

| Guide | Scope |
| --- | --- |
| [Quick Start & Installation](install.md) | 2-command scripted setup (`scripts/quickstart.sh`), host prerequisites, optional `vgsp`, and model config |
| [NOCA Studio Desktop IDE](studio.md) | Native GTK3+WebKit2 Multi-VM Looking Glass & SPICE Wall, prompting modes, 21 MCP tools, and AI Swarms |
| [VMfile Reference](vmfile.md) | Declarative Dockerfile-compatible `VMfile` directives (`desktop`, `airgap`, `gpu`, `display`, hooks) |
| [GPUs, Drivers & Looking Glass](drivers.md) | Vendor-neutral GPU backends, Linux OpenRM 570.144 / Windows WHQL 572.83 vGSP, Looking Glass B8 DXGI & IDD |
| [VMFE Architecture](vmfe-architecture.md) | Libvirt source-of-truth design, `vmfe-guest` NDJSON protocol, templates, disposables, and Open-IOV boundary |
| [CLI architecture](architecture.md) | Host components, request paths, state, and process ownership |
| [Gateway lifecycle](../hosted_docs/gateway_lifecycle.md) | Manifest ownership, user services, registration, and teardown |
| [Task protocol](cli-protocol-spec.md) | Native/Codex task launch, inspection, control, and Lite requests |
| [Controller overview](controllers.md) | Target APIs and links to detailed implementation guides |
| [Development controllers](dev-controllers.md) | Build signed Actions artifacts and install/test them with the CLI |
| [Credential storage](credential-storage.md) | Linux protected storage, references, recovery records, and token retirement |
| [SSH transport](ssh-transport.md) | Target host keys, connection authentication, desktop access, and TLS |
| [Signed agent images](signed-agent.md) | Image selection, signature verification, and trust |
| [MCP support](mcp-support.md) | Registry, OAuth, host relay, authorization, discovery, and sync |
| [VM artifact transfers](vm-transfer.md) | Host-mediated transfer scope, checksums, staging, and recovery |
| [Router guardrails](router-guardrails.md) | Optional model input checks and fail-closed behavior |
| [Dev Container](dev-container.md) | Editing and development tools |
| [Local GitHub Actions](local-github-actions.md) | Running Linux jobs locally and native build boundaries |

See [agent documentation](../agent/README.md) for planner/executor state and [hosted documentation setup](../hosted_docs/README.md) for Fern authoring and validation.
