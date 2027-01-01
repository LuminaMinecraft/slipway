# slipway

Ships releases of anything, in any language. A release is **files, a start command and a way to
tell that it works**. slipway signs it, gets it onto your servers, switches to it without
downtime, and goes back by itself if it fails.

One static binary for Linux and macOS, no dependencies.

## How a release flows

1. You push a tag. CI runs `slipway pack` once per platform, then `slipway publish`.
2. `publish` signs a manifest of every file's hash and uploads it to the store. A published
   version can never be changed.
3. The version decides the channel: `1.4.0-rc.1` goes to `rc`, `1.4.0` to `stable`. To ship the
   exact files you already tested: `slipway promote -version 1.4.0-rc.1 -channel stable`.
4. Each server notices within a minute, checks signature and hashes, and starts the new version
   **next to** the old one.
5. **Ready?** New connections move over. Open ones get up to `drain` (30 seconds) to finish on the
   old version, then it stops.
6. **Not ready?** Nobody was ever sent to it. The version is blocked and you get a message.
7. **Crashes later?** Three crashes in the first 10 minutes also block it, and the previous version
   comes back.
8. **Does the previous version not start either?** Then the release is probably not to blame, but
   something on the server, such as a mistake in the settings. Once the previous version works
   again, the release gets another chance, at most twice.

Publishing never moves a channel to an older version, so re-running an old CI job is harmless.

`slipway rollback` undoes a release on one server. `slipway promote` with an older version undoes
it everywhere.

## What can be shipped

| `slipway init -kind` | For | Updates |
|---|---|---|
| `service` | APIs, bots, workers, game servers | live if the server config has `listen` and the app is not `exclusive`; otherwise on the next restart, or right away with `"apply": "auto"` |
| `plugin` | files another program loads, such as Minecraft plugins | on the host's next restart, or right away with `"apply": "auto"` |
| `library` | npm, crates.io, PyPI, Maven, Go modules | published to that registry; no server part. For Rust, set the version in `Cargo.toml` first; for Gradle, do not fix one in `build.gradle`. A registry takes one channel per publish |

`init` recognises Go, Rust, Node, Bun, Python, Java, Kotlin, CMake and Make, and writes plain
commands into `slipway.json` for you to adjust. Anything else works the same way: write the build
command yourself.

```json
{
  "app": "web",
  "store": "github:YOUR-ORG/releases",
  "build": ["cargo build --release --locked"],
  "files": [{ "from": "target/release/web", "to": "web" }],
  "run": {
    "command": ["./web"],
    "ready": { "http": "http://127.0.0.1:${PORT}/health", "timeout": "60s", "hold": "5s" }
  }
}
```

- `ready` can check `http`, `tcp`, a `log` line (regular expression) or an `exec` command. A bot
  with no port should use `log`.
- `ready.fail` is a pattern for output that means failure although the program carries on. **Use it
  for plugins:** Paper and Velocity skip a broken plugin and still say "Done". If another plugin on
  the server prints such errors at every start, make the pattern name yours. Surest of all: let
  your plugin print a line once it works, and use that as `ready.log`.
- `run.exclusive: true` means two copies must never run at once. **Set it for anything that owns a
  world, a SQLite file or a bot login.**
- `.env`, `.npmrc`, private keys and `.git` are left out of releases, with a note, unless you name
  them exactly in `files`.
- `run.settings` lists settings files in the data directory that a new version may convert, such as
  `["config.toml"]`. If the update is undone, they are put back as they were. Anything that is
  replaced stays beside them as `config.toml.slipway-old`, and a file that somebody edited after
  the update is left alone. This covers going back to the version right before, not further.
- `run.stop` sets the signal, or a console line such as `"stdin": "stop"`.
- `${RELEASE_DIR}`, `${DATA_DIR}` and any variable set on the server can be used in commands.

## Where it runs

| Host | How |
|---|---|
| Linux server | [`deploy/slipway.service`](deploy/slipway.service) with [`deploy/web.json`](deploy/web.json) |
| Pterodactyl / Pelican | New Velocity server: import [this egg](deploy/pterodactyl-egg.json). Existing server of any kind: put `slipway` in its folder and set the startup command to `./slipway run -config minecraft.json` ([example](deploy/minecraft.json)). Console and stop button pass through. |
| Docker | slipway as entrypoint: [`deploy/Dockerfile.self-updating`](deploy/Dockerfile.self-updating) |
| Kubernetes | Bake verified files into an image with [`deploy/Dockerfile.fixed`](deploy/Dockerfile.fixed) and let the Deployment roll out. Do not run `slipway run` there; Kubernetes already does that job. |

The server also needs whatever the app needs to run, such as Node, Python or Java. Go, Rust, C, C++
and compiled Bun apps bring everything with them.

## Try it on your own machine

Install Go, then `go install github.com/LuminaMinecraft/slipway/cmd/slipway@latest`, or download a
binary from the [releases](https://github.com/LuminaMinecraft/slipway/releases) and compare it with
`SHA256SUMS`. In a project folder:

```sh
slipway keygen                    # prints where the private key is, and the public key
export SLIPWAY_SIGNING_KEY_FILE=~/.config/slipway/signing.key
slipway init                      # writes slipway.json; read it and fix what it got wrong
slipway pack    -version 1.0.0
slipway publish -version 1.0.0 -store dir:/tmp/store
```

Save this as `/tmp/agent.json`, with your app's name and your public key:

```json
{
  "dir": "/tmp/server",
  "store": "dir:/tmp/store",
  "keys": ["slipway-pub-..."],
  "service": { "app": "web" },
  "listen": { "PORT": ":8080" },
  "poll": "5s"
}
```

Start it with `slipway run -config /tmp/agent.json` and open `localhost:8080`. Then change something,
pack and publish `1.1.0`, and watch it switch. `slipway status`, `rollback` and
`unblock -version 1.1.0` take the same `-config`.

## Setting up for real

1. Store the private key as the CI secret `SLIPWAY_SIGNING_KEY` and keep an offline copy. Put the
   public key in each server's `keys`. **Never keep the private key inside a project folder.**
2. Create a private repository that holds **only releases**, with one commit in it. Servers then
   never need access to source code.
3. Make two fine-grained GitHub tokens for that repository: *Contents: write* for CI and
   *Contents: read* for servers.
4. Copy [`deploy/release.yml`](deploy/release.yml) into your project.

## Server configuration

`${NAME}` is replaced by that environment variable, which is handy for panels and containers.

| Key | Meaning | Default |
|---|---|---|
| `dir` | where slipway keeps releases and its state | required |
| `data` | the app's own files; they survive every update | `<dir>/data` |
| `store`, `keys` | where releases are, and whose signatures count | required |
| `service` | `app`, `channel`, and `pin` to stay on one version | channel `stable` |
| `run`, `plugins` | instead of `service`: a program you installed yourself, and what it loads | |
| `listen` | variable name to public address. The app must listen on the private port it finds in that variable | |
| `apply` | when an update needs a restart: `restart` waits for the next one, `auto` does it now | `restart` |
| `poll` | how often to look for updates | `1m` |
| `drain` | how long old connections may finish | `30s` |
| `restart` | `on-failure`, `always` or `never` | `on-failure` |
| `env` | variables for the app | |
| `proxyProtocol` | pass on the visitor's address | `false` |

A plugin release may contain config files too. If you changed one on the server and an update
changes it as well, yours stays and the new one is saved beside it as `config.yml.slipway-new`.
Changed jars and other binary files are replaced, and yours is kept as `.slipway-old`.

## Limits worth knowing

- Live switching covers TCP. UDP (Bedrock, voice chat) cannot be listed in `listen`.
- During a live update both versions run for a moment, so database changes must work with both.
- Long-lived connections are cut after `drain` (30 seconds by default).
- The app sees slipway's address as the client unless `proxyProtocol` is on and the app supports it.
- Someone who steals the signing key can ship anything. Require approval on the CI environment
  that holds it. To rotate: add the new
  public key to every server, put the old one in `oldKeys` in `slipway.json`, switch the CI
  secret, publish a new version to each channel, then remove the old key everywhere.
- Someone who controls the store cannot forge a release. They can hide new ones, and can show a
  brand-new server an older signed one, because it has no memory of a newer one yet.

## Developing

`go test -race ./...` runs the unit tests. `e2e/language.sh rust` ships a real app in that language.

## License

[MIT](LICENSE)
