# OBD Bridge

OBD Bridge exposes a bounded ENET diagnostic connection through the car's
existing Wi-Fi hotspot. Version `1.2.4` includes the ID7 control app and the
Store-managed `mgu-obd-adapter` companion service.

The bridge supports the observed bootmod3 (BM3) diagnostic protocol.
The BimmerLink connection over ENET Wi-Fi is experimental. Discovery, the
HSFZ keepalive, fault reads, and data reads are covered by simulated gateway
tests. BimmerLink on a phone with a real vehicle still needs validation.

> [!WARNING]
> Vehicle diagnostics can wake control units and alter their active diagnostic
> sessions even when persistent writes are blocked. Use OBD Bridge only while
> the vehicle is stationary, keep a recoverable diagnostic path available, and
> do not treat client discovery as proof that every vehicle or operation is
> supported.

Phones and computers join the car hotspot to connect. OBD Bridge:

- binds discovery and diagnostic listeners only to the selected hotspot
  interface;
- accepts clients from the hotspot subnet and permits one active client;
- relays a real vehicle gateway when one answers discovery;
- can use ID7's TASU service as a virtual route after reading and validating
  the vehicle VIN. Since `1.2.0` these TASU requests run inside the OBD Bridge
  app process, the same way the other MGU apps reach TASU, so **keep the OBD
  Bridge app open** while a phone is connected;
- forwards bounded identification, fault-reading, metadata, session, and
  tester-present operations; and
- refuses coding, clearing, actuator control, security access, ECU reset, and
  programming requests before they reach an ECU.

The UI can enable or disable the service, check the vehicle route, and save a
redacted diagnostic report. Routine status and exports omit VINs, serial
numbers, and raw diagnostic payloads.

## Try BimmerLink over ENET Wi-Fi

1. Install or update OBD Bridge `1.2.4` and its companion service in MGU Store.
   Park the vehicle and enable the car hotspot.
2. The **OBD Bridge** app starts automatically with the iDrive (about
   1-2 minutes after start-up). It must stay running; you do not have to open it. When the
   app connects to the service, the service reads the VIN once over TASU.
   Wait until the status shows `Vehicle route: tasu vin verified` and
   `app link: yes`. If it does not, press **Check route**.
3. Join the car's Wi-Fi hotspot on the phone. On iOS, grant BimmerLink Local
   Network access.
4. Select an ENET Wi-Fi adapter profile in BimmerLink, such as **MHD ENET Wi-Fi**
   if offered, then connect. The validated identity stays cached while the
   hotspot and the app stay up, so discovery is answered immediately.
5. Check whether BimmerLink identifies the vehicle and can read faults and live
   values. If a step fails, **Save diagnostics** in OBD Bridge exports the
   discovery counters and redacted diagnostic operation metadata.

Available reads depend on the vehicle, adapter profile, and diagnostic route.
The bridge uses HSFZ over IPv4. It blocks functions such as clearing faults,
battery registration, and actuator control.

## Use MotorScope over the car hotspot

MotorScope (iOS app or Windows on a laptop) connects like an ENET Wi-Fi
adapter: join the car hotspot, open **Fahrzeug suchen**, and MotorScope finds
the bridge at the MGU's hotspot address (for example `172.16.222.97`). Reads
work: identification, fault memory, live values and the ECU list. Coding,
clearing faults and other writes stay blocked by the bridge; MotorScope shows
them as blocked by the OBD Bridge.

### Changes in 1.2.4 (service 1.2.3)

- MotorScope opens a fresh diagnostic channel after every unanswered request.
  The service closed the shared TASU session on each disconnect and refused a
  reconnect that arrived before the old channel was cleaned up. A reconnect
  from the same device now takes over the stale channel (`tcpReplaced`), and
  the TASU session stays up between clients; leftover replies are discarded
  so they cannot reach the next client.
- An ECU that does not answer within 6 s (10 s after `NRC 78`) no longer ends
  the whole TASU session with `ecu_timeout`. Like a real ENET gateway, only
  that request goes unanswered. The private VIN route check still fails on it.
- Another device in the hotspot still cannot take over an active client.

### Changes in 1.2.3

- The app declares `mguAppStartType: autostart`, so MainApp starts it after
  boot and the TASU app relay is available without opening the app. On the
  G21 the other autostart apps start 80-100 s after boot.
- The outdated-service warning compares against the required service
  version, so an app-only update no longer warns. The service stays `1.2.2`.

### Changes in 1.2.2

- G21 test: all BimmerLink functions worked, but a connection error appeared
  right after connecting. One request was rejected by TASU's transport
  (`transport_rejected`), which ended the whole session. Like a real ENET
  gateway, the bridge now acknowledges such a request and lets only that
  request time out; the session continues. The VIN route check still treats
  it as a failure. Status counts these as `transportRejected`.
- Fixed the app relay key: it reused `sid`, which helper traces use for the
  UDS service ID, so request traces were dropped (status showed
  `TASU calls: 0`).
- Clearing the fault memory (`0x14`) stays blocked.

### Changes in 1.2.1

- First vehicle test (G21): BimmerLink connected over the app relay and read
  vehicle information. Live data and DPF failed because BimmerLink builds
  volatile dynamic DIDs (`0x2C 03/01 F3xx`), which were blocked. Clearing one
  F3xx DID and defining it from ordinary source DIDs is now allowed on any
  ECU. Define-by-memory-address stays limited to the observed BM3 forms.
- The app warns when the running service version differs from the app.

### Changes in 1.2.0

- TASU requests now run in the app process. The `1.1.x` standalone helper
  received TASU verdicts on the G21 but never a response event. The helper
  remains only as a fallback while the app is closed.
- A validated TASU identity stays cached for the hotspot session instead of
  30 seconds. Phone discovery no longer needs a route check right before
  connecting.
- Discovery keeps reading datagrams during a route check and answers the
  client once the identity is known. Padded identification requests are
  accepted.
- HSFZ vehicle identification over TCP is answered by the virtual gateway
  and forwarded to a real gateway.

## Build and test

Requirements:

- Node.js 22 or later
- Python 3.12 or later
- Go 1.23 or later (the committed `1.2.3` service binary was built with
  Go 1.24.7; another Go release produces a different binary hash)

From the repository root:

```sh
npm test
npm run test:obd
npm run build:obd
npm run build:apps
```

The app package and Linux amd64 service are committed with source fingerprints
and checksums. Rebuild the affected artifact after changing the app, shared
kit, native service, or TASU worker.

See the [service documentation](../../native/hu-obd-adapter/README.md) for the
network boundary and permitted diagnostic operations.
