# libs/capability

This library builds and runs a CRE capability as its own process. You write a constructor and a service. The library
supplies the command line, config, logs, telemetry, health endpoints, capabilities registry and debug UI.

```go
func main() {
	capability.Run("cron", service.New)
}
```

- [Get started](#get-started)
- [Run modes](#run-modes)
- [Debug UI](#debug-ui)
- [Dependencies](#dependencies)

## Get started

### 1. Create the capability

You need Go, `pnpm` and `protoc`. `make protoc` in the root of the repo installs `protoc`. You also need git access to
`chainlink-protos`.

`protofetch` gets the protos over SSH. If your SSH agent does not answer, the command can hang with no error. To use
HTTPS and the credential helper of git, set `PROTOFETCH_GIT_PROTOCOL=https`. This also applies to `go generate`.

```sh
pnpm install
cd libs
go run ./capability/cmd/newcapability --trigger --action --category scheduler --name mycap
```

Give `--trigger`, `--action`, or both. Add `--node` for a capability that runs in node mode, not DON mode. The command
creates a Go module in `scheduler/mycap`. The category `internal` is an exception: its modules go in
`internalcapabilities`.

| Path | Content |
|---|---|
| `main.go` | Calls `capability.Run`. |
| `protos/client.proto` | The API of the capability. |
| `protos/*_gen.go`, `protos/*.pb.go` | The generated messages and server. Do not edit them. |
| `protos/protostest` | Generated test helpers that call all the instances and compare the results. |
| `protos/production` | The generated protos of the released features. The SDKs are made from these. |
| `service/capability.go` | The config, the constructor and the implementation. |
| `service/capability_test.go` | Tests that run the capability in process. |
| `service/doccomments_gen.go` | The generated `--help` text of the config. Do not edit it. |

[`internal/example/capability`](internal/example/capability) is an example of the output.

The module uses a published version of `libs`, not the copy in your checkout. To try local changes to `libs`, run this in
the module, and remove the `replace` before you merge:

```sh
go mod edit -replace github.com/smartcontractkit/capabilities/libs=../../libs
```

### 2. Define the API

1. Edit `protos/client.proto`.
2. Tag each field, method and enum value with a feature. [`feature.proto`](feature/feature.proto) gives the rules.
3. Run `go generate ./...` in the module.

A new feature is `in_progress`. To release it, move it to `released` and generate again.

### 3. Write the implementation

Replace the echo code in `service/capability.go`. The constructor gets its dependencies from the injector:

```go
func New(i do.Injector) (*protos.ClientServer, error) {
	lggr, err := do.Invoke[logger.Logger](i)
	if err != nil {
		return nil, err
	}
	// ...
}
```

Add operator settings as fields of `Config`. The scaffold registers `Config` under the name of the capability. Run
`go generate ./...` after you change it, because the `--help` text comes from the field comments.

### 4. Test and run it

```sh
go test ./...
go run . embed 4 --capabilities.http-debug
```

Then open <http://localhost:8080/debug/capabilities/>.

`capabilitytest.Start` starts instances in a test. It uses the same dependencies as embed mode.

## Run modes

The first argument selects the mode. All the modes use the same constructor.

| | Embed | Regular | LOOP |
|---|---|---|---|
| Command | `embed <instances>` | `run` | `compat`, or no argument |
| Use it for | Local development and demos | A process that you start yourself | A process that the core node starts |
| Instances | As many as you give | 1 | 1 |
| Dependencies from | `EmbedInjector` | `RunInjector` | `RunInjector` |
| Capabilities registry | In process | The node at `capabilities.proxy-url`, or in process if not set | The same as regular mode. The node sets the URL. |
| HTTP port | `http.port` (default 8080) | `http.port` (default 8080) | `CL_PROMETHEUS_PORT`, which the node sets |

### Embed mode

```sh
go run . embed 4
```

Embed mode runs a full DON in one process, with no node. The instances share an in-process OCR network. Their peer IDs
and keys are derived from the instance number, so they are the same in each run. Do not use these keys for real
signatures.

The DON tolerates `F = (instances - 1) / 3` faults. Use 4 or more instances to get `F` of 1 or more.

Embed mode ignores `capabilities.proxy-url`.

### Regular mode

```sh
go run . run
```

Regular mode runs one instance and stops on `SIGINT` or `SIGTERM`. To connect it to a node, set the URL of each node
service that the capability uses, for example `--capabilities.proxy-url`, `--settings.url` and `--keystore.url`.

If you set `capabilities.proxy-url`, the process waits for the registry of the node to sync. It fails after one minute.

If a dependency has no URL, the constructor of the capability fails. For example, consensus needs `ocr.url` and
`ocr.peer-id`.

### LOOP mode

In LOOP mode, the core node starts the process and supervises it with `go-plugin`. You cannot start this mode from a
shell. The process serves an empty LOOP, which has health and lifecycle calls only. All other traffic uses gRPC
connections to a server that the node opens for this process.

The node side is
[`standard_capabilities_v2.go`](https://github.com/smartcontractkit/chainlink/blob/develop/core/services/standardcapabilities/standard_capabilities_v2.go).
It gives the process these values:

| Setting | Value |
|---|---|
| `--config` | A file with the job config |
| `CL_CAPABILITIES_PROXY_URL` | The capabilities registry |
| `CL_CAPABILITIES_CAPABILITY_DON_ID` | The ID of the capability DON, if the node can find it |
| `CL_SETTINGS_URL` | The CRE settings |
| `CL_KEYSTORE_URL` | The keystores |
| `CL_OCR_URL`, `CL_OCR_PEER_ID`, `CL_OCR_BOOTSTRAPPERS` | The OCR network |
| `CL_PROMETHEUS_PORT` | The HTTP port |

The node also passes each variable in the file that `CL_CAPABILITIES_ENV` names. These variables go to all the
capabilities of the node.

To make a node run a new capability in this mode, change these files in `chainlink`:

1. [`plugins/plugins.public.yaml`](https://github.com/smartcontractkit/chainlink/blob/develop/plugins/plugins.public.yaml):
   add the binary to the node image.
2. [`conversions.go`](https://github.com/smartcontractkit/chainlink/blob/develop/core/services/standardcapabilities/conversions/conversions.go):
   map the command to the capability ID, and the ID to the command.
3. [`delegate.go`](https://github.com/smartcontractkit/chainlink/blob/develop/core/services/standardcapabilities/delegate.go):
   add the command to `v2Command`. If you do not, the node starts the binary as a `StandardCapabilities` LOOP, and
   the start fails.
4. [`localbuild.go`](https://github.com/smartcontractkit/chainlink/blob/develop/core/scripts/cre/environment/environment/localbuild.go):
   add the binary to the local CRE environment.

Cron and consensus also have a `legacy` binary, for nodes that do not use this mode yet. A CRE setting selects the binary.
A new capability does not need a `legacy` binary.

### Config

You can set each value in three ways. The first one in this list that has a value wins:

1. A flag: `--cron.fastest-schedule-interval-seconds 30`
2. An environment variable: `CL_CRON_FASTEST_SCHEDULE_INTERVAL_SECONDS=30`
3. A YAML, JSON or TOML file: `--config config.yaml`

In a file, each value goes in the section of its namespace. An unknown key is an error.

```yaml
cron:
  fastestScheduleIntervalSeconds: 30
http:
  port: 8081
```

`--help` after a mode lists all the settings of that mode.

### HTTP endpoints

All the modes serve these endpoints:

| Path | Answer |
|---|---|
| `/livez` | 200 while the process can answer |
| `/startupz` | 200 after all the services start |
| `/readyz` | 200 when all the services are ready. 503 during shutdown |
| `/healthz` | 200 when all the services are healthy |
| `/metrics` | Prometheus metrics |
| `/debug/pprof/` | Go profiles |
| `/debug/capabilities/` | The debug UI, if it is on |

## Debug UI

The debug UI is a page that calls the methods of the capability. It sends each call to all the instances and shows where
the results differ. It works in all the modes, but embed mode is the most useful, because it has many instances.

> [!WARNING]
> The debug UI has no authentication, and the HTTP server listens on all network interfaces. In regular mode and LOOP
> mode, a call from the page is a real call. Do not turn it on in production.

1. Start the capability with the debug UI on:

   ```sh
   go run . embed 4 --capabilities.http-debug --http.port 8080
   ```

2. Open <http://localhost:8080/debug/capabilities/>.
3. Select a method.
4. Fill in the input. The form comes from the proto of the method.
5. Click **Invoke**.

### Read the result

- Green: all the instances gave the same result. The page shows it one time.
- Red, `instances disagree`: the page shows the result of each instance. Usually, this is a consensus bug.
- Red, `failed`: all the instances gave the same error.

A signed report is an exception. Each instance has its own signatures, so the page does not compare them. It shows the
signatures of each instance in `sigs`.

**Show bytes as** changes the format of byte fields to hex or base64.

### Triggers

**Invoke** on a trigger registers it on all the instances. Its events show under **Subscriptions**. The page acknowledges
each event with `AckEvent`. The scaffolded `AckEvent` returns an error, so each event shows `failed to ack` until you
implement it.

- **Stop** unregisters the trigger.
- **Delete** removes a stopped trigger from the page.

A trigger stays registered when you close the page. The process keeps the last 1000 events of each trigger.

### Request metadata

The page fills in each empty metadata field. Some values, such as the workflow and execution IDs, are new for each call.
Others, such as the DON ID, are always the same. To use the same IDs again, click **populate realistic values**, or type
your own values.

### Different inputs for different instances

Use this to test how the DON reacts when nodes see different data.

1. Open **Per-instance values**.
2. Select **split instances into groups**.
3. Assign instances to each group, and fill in the input of each group.
4. Click **Invoke**.

The page does not call an instance that is in no group. Use this to simulate a node that is down.

## Dependencies

The library uses [`samber/do`](https://github.com/samber/do) for dependency injection. A dependency is registered by its
Go type. There are two injectors:

- `capability.RunInjector`: for regular mode and LOOP mode.
- `capability.EmbedInjector`: for embed mode and `capabilitytest`.

`capability.Injectors` registers on both.

### Use a dependency that exists

Call `do.Invoke` in the constructor.

| Type | Import | Content |
|---|---|---|
| `logger.Logger` | None | The logger of the instance |
| `clockwork.Clock` | None | The clock |
| `limits.Factory` | None | Limits that follow the CRE settings |
| `registry.CapabilitiesRegistry` | None | The capabilities registry |
| `capability.CapabilitiesConfig` | None | The DON ID and the shard index |
| `capability.InstanceInfo` | None | The index of the instance and the number of instances |
| `loop.GRPCOpts` | None | gRPC options with metrics and traces |
| `keystore/ocr.Client` | [`keystore`](keystore) | The OCR keys of the node |
| `ocr.Network` | [`ocr`](ocr) | The OCR network of the node. Give it to `ocr.NewRegistryOracle`, or to `ocr.NewRegistryOracle3_1` for OCR 3.1. |

OCR 3.1 works only in embed mode, because the node does not supply its network yet. In the other modes,
`ocr.NewRegistryOracle3_1` returns an error. [`storage`](../../internalcapabilities/storage) is an example.

If the table gives a package, import it. Its `init` function registers the dependency. If you do not use the package
directly, use a blank import:

```go
import _ "github.com/smartcontractkit/capabilities/libs/capability/keystore"
```

The library registers the types with no import after yours, so your own registration of one of these types has no effect.
In a test, use `capability.WithProvider` to replace any dependency.

### Add a dependency that does not use the node

Register it on both injectors, in the package of the capability:

```go
func init() {
	capability.Injectors.MustProvide(func(do.Injector) (Parser, error) { return newParser(), nil })
}
```

Obey these rules:

- Register each type one time for each injector. A second registration panics when the process starts.
- Use `MustProvide` for an object with state. Each embedded instance then gets its own object. `MustProvideValue` gives
  the same object to all the instances.
- Close what you open. The library starts and closes the capability, but not its dependencies.

### Add a dependency that the node supplies

You need a change in this repo and a change in `chainlink`. Use [`keystore`](keystore) as a model. For a dependency that
streams, use [`ocr`](ocr).

#### In this repo

1. Make a package in `libs/capability` for the dependency. Define the Go interface that a capability uses.
2. Define a gRPC service for it. Write a client that implements the interface, and a `RegisterServer` function for the
   node. See [`keystore/ocr/remote`](keystore/ocr/remote).
3. Write an in-process version for embed mode. If the instances must differ, get `capability.InstanceInfo` and use its `ID`.
4. Register the config and the two versions:

   ```go
   const ConfigNamespace = "blobstore"

   // Config points this process at the node's blob store.
   type Config struct {
   	// URL is the gRPC target the node serves its blob store on.
   	URL string
   }

   func init() {
   	capability.RunInjector.MustProvideConfig(ConfigNamespace, &Config{})
   	capability.RunInjector.MustProvide(newNodeStore)
   	capability.EmbedInjector.MustProvide(newEmbeddedStore)
   }

   func newNodeStore(i do.Injector) (Store, error) {
   	cfg, err := do.Invoke[*Config](i)
   	if err != nil {
   		return nil, err
   	}

   	if cfg.URL == "" {
   		return nil, errors.New("blobstore.url is not set, so the node lends this process no blob store")
   	}

   	grpcOpts, err := do.Invoke[loop.GRPCOpts](i)
   	if err != nil {
   		return nil, err
   	}

   	conn, err := capability.Dial(grpcOpts, cfg.URL)
   	if err != nil {
   		return nil, fmt.Errorf("failed to create blob store client for %s: %w", cfg.URL, err)
   	}

   	return newRemoteClient(conn), nil
   }

   func newEmbeddedStore(do.Injector) (Store, error) {
   	return newMemoryStore(), nil
   }
   ```

   This config adds the flag `--blobstore.url` and the variable `CL_BLOBSTORE_URL`.
5. Add `&blobstore.Config{}` to [`internal/docgen/main.go`](internal/docgen/main.go). Then run `go generate .` in
   `libs/capability`.
6. Test the client against the server, and test the two constructors. See
   [`remote_test.go`](keystore/ocr/remote/remote_test.go) and [`dependency_test.go`](keystore/dependency_test.go).
7. Merge the change. `chainlink` needs the commit.

#### In chainlink

The code is in
[`core/services/standardcapabilities`](https://github.com/smartcontractkit/chainlink/tree/develop/core/services/standardcapabilities).

1. Update `github.com/smartcontractkit/capabilities/libs` in `go.mod` to your commit. Then run `make gomodtidy`.
2. Implement the interface with the service of the node.
   [`ocr_keystore.go`](https://github.com/smartcontractkit/chainlink/blob/develop/core/services/standardcapabilities/ocr_keystore.go)
   is a model. If the dependency is a keystore, add it to `keystore.Keystores` in this repo and go to step 4.
3. In `standard_capabilities_v2.go`, add a field to `V2Params` and `V2`. In `V2.Start`, register the server and set the
   variable:

   ```go
   if s.blobStore != nil {
   	blobstore.RegisterServer(srv.Server, s.blobStore)
   	envVars = append(envVars, "CL_BLOBSTORE_URL="+srv.addr())
   }
   ```

   If a message can be larger than the limit in `newGRPCServer`, increase the limit.
4. In `delegate.go`, set the field in `newServicesV2`. If the delegate does not have the service of the node, add a
   parameter to `NewDelegate` and set it in
   [`application.go`](https://github.com/smartcontractkit/chainlink/blob/develop/core/services/chainlink/application.go).
5. Add a test that starts a `V2` and calls the dependency.
   [`ocr_keystore_test.go`](https://github.com/smartcontractkit/chainlink/blob/develop/core/services/standardcapabilities/ocr_keystore_test.go)
   is a model.
6. Update the `gitRef` of each capability that uses the dependency in `plugins/plugins.public.yaml`.

A `legacy` binary does not use the injectors. It gets its dependencies from `core.StandardCapabilitiesDependencies`, in
its own `main.go`.
