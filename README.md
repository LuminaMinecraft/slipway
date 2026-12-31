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
5. **Ready?** New connections move over, open ones finish on the old version, then it stops.
6. **Not ready?** Nobody was ever sent to it. The version is blocked and you get a message.
7. **Crashes later?** Three crashes in the first 10 minutes also send it back.

Publishing never moves a channel to an older version, so re-running an old CI job is harmless.

`slipway rollback` undoes a release on one server. `slipway promote` with an older version undoes
it everywhere.

## What can be shipped

| `slipway init -kind` | For | Updates |
|---|---|---|
| `service` | APIs, bots, workers, game servers | live, or on restart if `exclusive` |
| `plugin` | files another program loads, such as Minecraft plugins | on the host's next restart |
| `library` | npm, crates.io, PyPI, Maven, Go modules | published to that registry; no server part |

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
- `run.exclusive: true` means two copies must never run at once. **Set it for anything that owns a
  world, a SQLite file or a bot login.**
- `run.stop` sets the signal, or a console line such as `"stdin": "stop"`.
- `${RELEASE_DIR}`, `${DATA_DIR}` and any variable set on the server can be used in commands.

## Where it runs

| Host | How |
|---|---|
| Linux server | [`deploy/slipway.service`](deploy/slipway.service) with [`deploy/web.json`](deploy/web.json) |
| Pterodactyl / Pelican | Put `slipway` in the server folder and set the startup command to `./slipway run -config minecraft.json` ([example](deploy/minecraft.json)). Console and stop button pass through. |
| Docker | slipway as entrypoint: [`deploy/Dockerfile`](deploy/Dockerfile), part A |
| Kubernetes | Bake verified files into an image (part B) and let the Deployment roll out. Do not run `slipway run` there; Kubernetes already does that job. |

## Setting up

1. `slipway keygen`. Store the private key as the CI secret `SLIPWAY_SIGNING_KEY` and keep an
   offline copy. Put the public key in each server's `keys`.
2. Create a private repository that holds **only releases**, with one commit in it. Servers then
   never need access to source code.
3. Make two fine-grained GitHub tokens for that repository: *Contents: write* for CI and
   *Contents: read* for servers.
4. Copy [`deploy/release.yml`](deploy/release.yml) into your project.

The store can also be `dir:/path`, or `https://...` for a web server that serves such a directory.

## Limits worth knowing

- Live switching covers TCP. UDP (Bedrock, voice chat) cannot be listed in `listen`.
- During a live update both versions run for a moment, so database changes must work with both.
- Long-lived connections are cut after `drain` (30 seconds by default).
- The app sees slipway's address as the client unless `proxyProtocol` is on and the app supports it.
- Someone who steals the signing key can ship anything. Require approval on the CI environment
  that holds it. To rotate: add the new
  public key to every server, put the old one in `oldKeys` in `slipway.json`, switch the CI
  secret, publish a new version to each channel, then remove the old key everywhere.
- Someone who controls the store cannot forge or replay a release, but can hide new ones.

## Developing

`go test -race ./...` runs the unit tests. `e2e/language.sh rust` ships a real app in that language.
