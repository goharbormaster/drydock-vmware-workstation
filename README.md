# VMware Workstation Drydock

<a href="#contributors"><img src="https://img.shields.io/badge/all_contributors-0-orange.svg?style=flat-square" alt="All Contributors"></a>

Deploys and manages Kubernetes cluster virtual machines on a local **VMware Workstation Pro** instance via the `vmrest` REST API.

> **Note:** Intended for local development and lab environments.

## Installation via HarborMaster CLI

Install this drydock into HarborMaster from its GitHub release
(SHA-256-verified) with one command:

```bash
harbormaster drydock install goharbormaster/drydock-vmware-workstation
# or by bare name via the plugin index (latest release):
harbormaster drydock install vmware-workstation
```

Requires the `drydocks:manage` permission on the HarborMaster server.
Afterwards the plugin appears in the Drydocks view with its connection
settings. Building from source is covered below.

## Prerequisites

1. **VMware Workstation Pro** installed on the host machine (Windows or Linux).
2. **VMware Tools** (`open-vm-tools` on Linux) installed inside the base VM template so `vmrest` can report guest IPv4 addresses.
3. **Configured `vmrest` credentials** (run once before starting the API service):

```bash
vmrest -C
```

4. **Running `vmrest` REST API service** (listens on `http://127.0.0.1:8697` by default):

```bash
vmrest
```

See the official [VMware Workstation REST API documentation](https://techdocs.broadcom.com/us/en/vmware-cis/desktop-hypervisors/workstation-pro/17-0/using-vmware-workstation-pro/using-vmware-workstation-pro-rest-api/use-the-vmware-workstation-pro-rest-api-service.html) for HTTPS and advanced configuration options.

## Connection fields

| Field | Required | Default | Description |
|---|---|---|---|
| `baseURL` | yes | `http://127.0.0.1:8697` | Endpoint URL of the running `vmrest` service |
| `username` | yes | — | Username configured via `vmrest -C` |
| `password` | yes | — | Password configured via `vmrest -C` (write-only in the API) |

## Additional fields

| Field | Default | Description |
|---|---|---|
| `maxConcurrentVMOperations` | `1` | Host-level cap on parallel VM operations (clone/power/delete concurrency) |

Per-node fields, rendered per disk / per network interface in the create/add-node dialogs:

| Field | Target | Default | Description |
|---|---|---|---|
| `controllerType` | disk | `lsilogic` | Disk controller type for this disk: `lsilogic`, `buslogic`, or `pvscsi` |
| `type` | network | `nat` | Network type for this interface: `bridged`, `nat`, `hostonly`, or `custom` |
| `vmnet` | network | — | VMnet name when `type` is `custom` |

A legacy deployment-wide `additional.disksControllerType` value is still honored as the fallback when a disk carries no per-disk `controllerType`.

## Plugin settings (Settings → Drydocks)

| Setting | Default | Description |
|---|---|---|
| `operationTimeoutSeconds` | `300` | Per-operation vmrest timeout (clone, power on/off, delete, HTTP client) |
| `ipLookupTimeoutSeconds` | `120` | Overall budget for GetVMIP while waiting for a guest DHCP address |
| `ipPollIntervalSeconds` | `3` | Delay between vmrest IP polls during IP lookup |

## How HarborMaster mapping works

- **Template cloning:** the deploy form's template is a base VM in the vmrest inventory. Clones are registered under the cluster's folder in the inventory, with unique MAC and BIOS UUID values regenerated in the `.vmx` file (the template's identity would otherwise collide across nodes).
- **Hardware & networks:** requested vCPU/RAM are applied, NICs are configured per interface (`bridged`/`nat`/`hostonly`/`custom` + VMnet), and additional disks are attached as new virtual disks on an `lsilogic`/`buslogic`/`pvscsi` controller (per-disk `controllerType`).
- **Idempotent resume:** re-running a deploy without `force` resumes an existing VM instead of cloning again — powered-off VMs are reconciled (hardware, NICs, missing disks attached, MAC/UUID kept if already regenerated) and powered on; a running VM missing configured disks is gracefully shut down, attached, and powered back on. `force` destroys and recreates.
- **IP discovery:** `GetVMIP` polls vmrest for the guest-reported IPv4 until the lookup budget expires (requires VMware Tools in the template).
- **Lifecycle & power:** full creation, graceful guest shutdown with hard power-off fallback, forced recreation (`force: true`), and deletion via vmrest.

## Build & install

Built by `cmd/tools/buildplugins` into `plugins/drydocks/<os>/<arch>/vmware-workstation.hdp` (+ this README as `vmware-workstation.md`) like every plugin, or upload the binary in the Drydocks view / `harbormaster drydock install`. The plugin talks to a local `vmrest` service, so it normally runs on the same host (or a reachable vmrest endpoint) as HarborMaster.


## Contributors

<!-- ALL-CONTRIBUTORS-LIST:START - Do not remove or modify this section -->
<!-- prettier-ignore-start -->
<!-- markdownlint-disable -->
<!-- markdownlint-restore -->
<!-- prettier-ignore-end -->

<!-- ALL-CONTRIBUTORS-LIST:END -->

This project follows the [all-contributors](https://github.com/all-contributors/all-contributors) specification. Contributions of any kind welcome!
