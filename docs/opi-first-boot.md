# First boot (Orange Pi / Raspberry Pi)

This is the plain-English walkthrough for getting a freshly flashed Doimus board onto your Wi-Fi
and paired with the mobile app. You do not need a monitor, a keyboard, an Ethernet cable or a
terminal for the happy path.

> If you have not written the image to a card yet, do that first — see
> [Build your own](https://doimus.com/getting-started) or the *IoT Images* section of the
> [main README](../README.md).

---

## What you need

- A flashed microSD card, inserted into the board
- The board's power supply
- A phone with the Doimus app installed
- Your Wi-Fi network name and password

---

## 1. Power on the board

Connect power. The board boots and, within about a minute, starts its own Wi-Fi
access point named **Doimus**. You will not see anything on a screen — there is no screen.

Give it a minute on first boot. It needs internet access to pull its container image,
which is why it asks you for your Wi-Fi first.

## 2. Give it your Wi-Fi

There are two ways to get the board onto Wi-Fi:

**Option A — Wi-Fi config file (simplest):** after flashing, a small FAT32 partition
named **`DOIMUS`** appears on the card (readable on macOS, Windows and Linux). Create a
file called `wifi.txt` on it with your network:

```
ssid=MyNetwork
password=mywifipassword
```

Eject the card, boot the board — it joins that network on first boot and you can skip
the next step entirely.

**Option B — Wi-Fi access point (no file editing):** with no `wifi.txt`, the board
advertises a Wi-Fi access point:

- **Network:** `doimus`
- **Password:** `doimussetup`

The access point is available for **15 minutes after each boot**, then it turns
itself off (the password is fixed, so it isn't left broadcasting indefinitely).
If it's gone, power-cycle the board to reopen the window.

1. On your phone (or laptop) join the **`doimus`** Wi-Fi network.
2. Open the Doimus app and start the flow to **set up a new hub**.
3. Pick your home Wi-Fi network and type its password. The board joins it and the app
   continues.

As soon as the hub receives your credentials it **drops the setup network**, so your
phone returns to your normal Wi-Fi by itself — if it stays on `doimus`, switch back in
Wi-Fi Settings. If the password was wrong, `doimus` reappears for a retry.

If the app is not available yet, you can do the same from a browser on the phone:
`http://192.168.4.1/scan` lists networks and
`POST http://192.168.4.1/configure` (`{"ssid":"…","password":"…"}`) joins one.

Once it is on Wi-Fi, the board announces itself on your local network and the app continues.

## 3. Pair with the PIN

On first boot the hub generates a six-digit **pairing PIN**.

- On the board's **first ever boot**, the PIN is written to a file on the hub and printed to the
  hub's log. If you have a monitor attached it appears there; otherwise read it from the hub
  (see *Reading the PIN* below).
- In the app, enter the six digits when prompted.

On success the hub issues the app a long-lived token. You should not need the PIN again for this
phone.

> **Save the PIN.** It is the master credential for your hub — anyone with it can pair and gets the
> same access you do. Put it in your password manager.

## 4. You're done

The app now shows your dashboard. Add devices by installing plugins from the catalog, then create
rooms and automations.

---

## Maintenance access (SSH)

The image ships with a default user for maintenance:
- **Username:** `doimus`
- **Password:** `doimus`

Connect via SSH:
```bash
ssh doimus@<board-ip>
# password: doimus
```

Change the password after first login with `passwd`.

## Reading the PIN

If you cannot see the hub's log, read the current code from the hub over SSH:

```bash
# Development
make pin

# Production Orange Pi
make pi-pin
```

Or, on the hub itself:

```bash
doimus pin          # print the current code
doimus pin reset    # issue a new code, keep everything else
```

## If you lose the PIN

Resetting the PIN is **non-destructive** — devices, automations, plugin settings and already-paired
phones are all left alone.

```bash
make pin-reset        # development
make pi-pin-reset     # production Orange Pi
```

Do **not** wipe the data volume just to recover a code: `make reset` (and deleting
`/opt/doimus/data`) is a factory reset that erases everything.

## If the board does not come up

- **The `doimus` Wi-Fi network does not appear after ~2 minutes.** Eject the card and read
  `boot-debug.log` / `provision.log` on the **`DOIMUS`** partition from your computer — the
  board writes its provisioning log there. Also check the card is written to the whole card,
  not a partition, and that power is adequate (a weak supply causes boot loops).
- **Wi-Fi credentials rejected.** Double-check the network name; 2.4 GHz networks are the most
  reliable for provisioning. In `wifi.txt`, `ssid=` is the exact network name and
  `password=` is the Wi-Fi password (blank is fine for open networks).
- **The hub needs internet on first boot** to pull its image. If your network blocks that, the
  board will not finish starting until it can reach the container registry once.

---

## Where things live

| Item | Location |
|---|---|
| Hub data (database, config, plugins) | `/opt/doimus/data` on the board |
| Plaintext pairing PIN | `<data>/pairing-pin.txt` (mode `0600`) |
| bcrypt hash of the PIN | `<data>/config.yaml` → `server.pin_hash` |

See the [main README](../README.md) for the full architecture, configuration and upgrade details.
