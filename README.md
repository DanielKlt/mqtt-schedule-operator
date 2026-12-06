# mqtt-schedule-operator

A Kubernetes operator for time schedules of Zigbee devices via zigbee2mqtt and MQTT
(formerly `mqtt-heater-operator`):

- `HeatingSchedule` (`heating.home/v1alpha1`): the built-in weekly schedule of radiator
  thermostats (SONOFF TRVZB), see below.
- `PlugSchedule` (`power.home/v1alpha1`): switches smart plugs on and off at set times, see
  [Plug schedules](#plug-schedules).

The schedule is written **into the TRV itself**, so heating keeps following it even when the
cluster, Mosquitto or zigbee2mqtt is down. The operator only needs to be up to change it.

```yaml
apiVersion: heating.home/v1alpha1
kind: HeatingSchedule
metadata:
  name: living-room
  namespace: home-system
spec:
  devices: [living_room/heater]   # zigbee2mqtt friendly names
  defaultTemperature: 17          # °C outside all rules
  rules:
    - days: [Mon, Tue, Wed, Thu, Fri]
      from: "06:30"
      to: "08:00"
      temperature: 21
    - days: [Sat, Sun]
      from: "08:00"
      to: "23:00"
      temperature: 21
  # mode: auto        # auto (follow schedule) | heat (manual setpoint) | off
  # suspend: false    # true = leave devices untouched
```

```
$ kubectl -n home-system get hs
NAME          DEVICES                  MODE   READY   LAST APPLIED
living-room   ["living_room/heater"]   auto   True    2m
```

`status.schedule` shows what was written per weekday, e.g. `monday: "00:00/17 06:30/21 08:00/17"`,
and `status.devices[].inSync` whether the TRV reports that schedule back.

## How it works

1. `spec` is converted into one transition string per weekday (`HH:MM/°C`, starting at 00:00).
   Invalid specs (overlapping rules, more than 6 changes a day, not a 0.5 °C step) are reported as
   `Ready=False / InvalidSchedule` and nothing is written.
2. The operator publishes `system_mode` and `weekly_schedule_<day>` to `zigbee2mqtt/<device>/set`.
3. It subscribes to `zigbee2mqtt/#` and compares what each TRV reports. A device that drifts
   (e.g. after a reset) gets the schedule again, at most every 2 minutes. Exception: a TRV in
   `mode: auto` that reports `heat` was set by hand (button, Home Assistant). That setpoint is
   kept until the next temperature change in the schedule; then the operator switches the TRV
   back to `auto`. A routine resync in between rewrites the schedule but leaves the mode alone.
   The override is tracked in memory: after an operator restart it lasts until the then-next change.
4. Every schedule is re-published after `--resync-interval` (default 6h) regardless.

Limits: rules can't cross midnight (split them into `22:00–24:00` and `00:00–06:00`), and the
TRV keeps its own clock, so times are TRV local time.

## Manual overrides

`spec.pausedUntil` (an RFC 3339 time) pauses a schedule: until then the operator writes nothing to its
devices, not even drift corrections, and `Ready` is `False` with reason `Paused`. Right after that time it
re-applies the weekly schedule and `mode` once and removes `pausedUntil` again, so the `PAUSED UNTIL`
column of `kubectl get hs` / `kubectl get ps` only shows active pauses.

mqtt-chat-service sets it on `heater <raum> <grad> [dauer]` and switches the TRV to `heat` meanwhile, so
manual temperatures hold for the given time. By hand:

```sh
kubectl -n home-system patch hs living-room --type merge -p '{"spec":{"pausedUntil":"2026-11-16T18:00:00+01:00"}}'
```

The field is not in Git, so Flux leaves it alone. `kubectl get hs` shows it in the `PAUSED UNTIL` column.

## Plug schedules

Plugs such as the SONOFF S60ZBTPF can't store a schedule, so for a `PlugSchedule` the operator itself
publishes `{"state":"ON"}` / `{"state":"OFF"}` to `zigbee2mqtt/<plug>/set` at every switching time. While
the cluster is down nothing switches.

```yaml
apiVersion: power.home/v1alpha1
kind: PlugSchedule
metadata:
  name: office-daniel
  namespace: home-system
spec:
  devices: [office_room/plug/daniel]
  defaultState: "OFF"           # outside all rules (default OFF)
  timeZone: Europe/Berlin       # default
  rules:
    - days: [Mon, Tue, Wed, Thu, Fri]
      from: "08:00"
      to: "18:00"
      state: "ON"               # default ON
```

- The operator switches only **on edges**: when a switching time is reached, after a spec change and
  when a pause ends. In between it leaves the plugs alone, so a plug switched by its button or in the
  zigbee2mqtt UI keeps that state until the next switching time.
- `status.desiredState`, `status.nextState` and `status.nextTransitionTime` say what the plan wants now
  and when it switches next; `status.devices` shows each plug's reported state.
- Rules on one day must not overlap; split rules that cross midnight (`22:00–24:00` and `00:00–06:00`).
  Adjacent rules with the same state don't cause a switch.
- `spec.pausedUntil` works as for heating: until then nothing is switched, afterwards the plan's state
  at that moment is applied once. mqtt-chat-service sets it to `status.nextTransitionTime` on a manual
  `plug … an|aus` (or to now + the given duration).
- `spec.offOnly: true` only ever switches off (e.g. a TV off at midnight, switched on only by hand):
  switch-on times, new schedules and pause ends never switch on, and `status.nextTransitionTime`
  names the next switch-off.

```sh
kubectl -n home-system get ps     # DESIRED, NEXT, NEXT AT, READY, PAUSED UNTIL
```

## Configuration

| Setting | Env / flag | Default |
|---|---|---|
| Broker | `MQTT_BROKER` / `--mqtt-broker` | `tcp://mosquitto.home-system.svc.cluster.local:1883` |
| User | `MQTT_USERNAME` | `schedule-operator` (set in `config/manager/manager.yaml`) |
| Password | `MQTT_PASSWORD` | key `schedule-operator` of the `mosquitto-users` Secret (created by the `ensure-mqtt-user` Job) |
| Base topic | `Z2M_BASE_TOPIC` / `--z2m-base-topic` | `zigbee2mqtt` |
| Resync | `--resync-interval` | `6h` |

The operator is deployed into `home-system`, next to Mosquitto, so it can read `mosquitto-users`.

## Release pipeline

`.github/workflows/release.yml` runs on every push to `main`:

1. `make test` (unit tests + envtest)
2. builds `ghcr.io/danielklt/mqtt-schedule-operator:sha-<commit>` (and `:latest`) for linux/amd64
3. renders `make build-installer` for that tag and commits it to
   `DanielKlt/home-automation` under `clusters/server-01/mqtt-schedule-operator/`
   (`kustomization.yaml` + `install.yaml`). Flux applies it from there.

One-time setup:

- **GitOps access:** a GitHub App installed on `home-automation` with *Contents: read & write*.
  Store its ID as repository **variable** `GITOPS_APP_ID` and its private key as **secret**
  `GITOPS_APP_PRIVATE_KEY`.
- **Image pulls:** make the ghcr package public (Package settings → Change visibility), or add an
  `imagePullSecret` to the Deployment.
- **MQTT user:** nothing to do. The `ensure-mqtt-user` Job (shipped in `install.yaml`) adds a
  `schedule-operator` key with a random password to `mosquitto-users` if it is missing and restarts
  Mosquitto. Existing users are never changed; run the operator binary with `--ensure-mqtt-user=<name>`
  to do the same by hand.

Keep `HeatingSchedule` resources outside the generated folder (e.g. `clusters/server-01/home-system/heating/`)
so releases never overwrite them.

## Development

```sh
make test            # unit tests + envtest
make run             # run against the current kubeconfig (needs MQTT_* env and a reachable broker)
make test-e2e        # Kind cluster + Mosquitto + fake TRV, exercises HeatingSchedule and PlugSchedule CRs (needs kind and docker)
make build-installer IMG=ghcr.io/danielklt/mqtt-schedule-operator:dev   # render dist/install.yaml
```

After changing `api/v1alpha1`, run `make generate manifests`.

## Dependency updates

Dependabot (`.github/dependabot.yml`) opens PRs every weekday (Mon-Fri, 06:00) for Go modules and
GitHub Actions. The `dependabot-merge` job in `.github/workflows/test.yml` squash-merges every update,
majors included, once Lint, Unit tests and E2E tests have passed on exactly that commit. It doesn't
rely on branch protection or GitHub auto-merge, which private repos on GitHub Free don't have.
The merge triggers the Release workflow, so updates are deployed automatically.

One-time setup: the merge uses the Release workflow's GitHub App (a push with `GITHUB_TOKEN` would not
start the release). Install that app on this repo too with *Contents*, *Pull requests* and *Workflows:
read & write* (*Workflows* because GitHub Actions updates change files in `.github/workflows/`), and run
`~/workspace/snippets/set-gitops-credentials.sh` again: it also stores `GITOPS_APP_PRIVATE_KEY` as a Dependabot secret,
because workflows started by Dependabot only see Dependabot secrets.
