# Data Protection — Doimus hub

Records of processing and data-protection notes for the Doimus hub (`doimus-core`). This is the
Art. 30-style record that supports the public [Privacy Policy](https://doimus.com/privacy-policy).

> Informational, not legal advice. Have a qualified attorney review before relying on it.

## 1. Roles

| Role | Entity | For what |
|---|---|---|
| Controller (hub) | the hub operator (you) | all data stored on the hub |
| Controller (services) | Matteo Crippa (Italy) | the push relay `push.doimus.com`, this website and support |
| Sub-processors | Cloudflare, Apple APNs, Google FCM | see §5 |
| Other recipients | Hugging Face, GitHub, Tally, Apple App Store, Google Play | see §5 |

The hub is self-hosted: Matteo Crippa never receives, and cannot read, on-hub data. (The one exception is the opt-in push relay, which receives a device push token and the notification's title and body — see §5.)

## 2. Legal bases

- **Contract / household control** — device state, rooms, automations, plugin configuration: needed to run the hub for its operator.
- **Consent** — notifications, weather, camera features and cloud plugins: enabled by the operator, withdrawable at any time by disabling the feature.
- **Legitimate interest** — website delivery and security, the push relay, and responding to support messages: necessary to provide, support and secure these services.

## 3. Records of processing (ROPA)

| Data | Purpose | Basis | Where stored | Retention |
|---|---|---|---|---|
| Device names, rooms, state | serve the app | contract | `devices`, `rooms` | until deleted / factory reset |
| Automations, execution logs | run rules | contract | `automations`, `automation_execution_logs` | logs 30 days; automations until deleted |
| Plugin config / credentials | connect devices | contract | `plugins.config` (AES-256-GCM) | until uninstalled |
| Pairing PIN | pair a phone | contract | `config.yaml` (bcrypt) + 0600 `pairing-pin.txt` | until rotated / reset |
| Session tokens | authenticate | contract | `refresh_tokens` (SHA-256) | refresh 365 d sliding |
| Activity timeline | history / notifications | consent | `device_state_timeline` | 24 h |
| Energy samples / aggregates | consumption view | consent | `device_*energy*`, `device_state_samples` | samples 48 h; aggregates until deleted |
| Camera / alarm snapshots | live view | consent | `{dataDir}/images/…` | until deleted |
| Weather geo (lat/lon) + API key | forecast | consent | `hub_config` (encrypted) | until cleared |
| Vendor OAuth tokens | cloud plugins | consent | `plugin_oauth` (encrypted) | until the plugin is removed |

## 4. Retention — deliberate indefinite storage

Device/room metadata, energy aggregates, automations, plugin configuration and OAuth credentials
are kept **until the operator deletes them or performs a factory reset**. This is deliberate and
consistent with the storage-limitation principle (Art. 5(1)(e)): the purpose — running the
operator's own smart home — is ongoing, the data lives on the operator's own hardware, and
deletion is under the operator's direct control. Nothing in this table is retained on our side.

## 5. Recipients and international transfers

| Recipient | Role | Data | Transfer mechanism |
|---|---|---|---|
| Cloudflare | website and relay hosting | visitor IP/metadata; device push tokens; hashed recovery secret | EU-US Data Privacy Framework |
| Apple APNs | iOS push delivery | device token, title, body | Apple's own mechanism |
| Google FCM | Android push delivery | device token, title, body | Google's own mechanism |
| OpenWeatherMap | weather forecast | lat/lon (only if weather is configured) | provider's own terms |
| Hugging Face | AI model download | IP/request metadata | provider's own terms |
| GitHub | software updates, plugin catalog and plugin downloads | IP/request metadata | provider's own terms |
| Tally | support form | the information you choose to submit | provider's own terms |
| Apple App Store / Google Play | purchases | store account and purchase status | store's own terms |

## 6. Data-subject rights

On-hub data is under the operator's control. The hub exposes the primitives needed to honour
requests:

- **Access / portability** — full backup: `GET /api/v1/system/backup`.
- **Erasure** — device delete cascades samples, energy rows and automations
  (`registry.Store.DeleteDevice`); activity-wipe endpoints; factory reset.
- **Relay-side erasure** — request deletion through https://doimus.com/support (the relay has an admin hard-delete). Disabling notifications stops sends but may leave tokens stored.

Requests addressed to Matteo Crippa: https://doimus.com/support (30-day response).

## 7. DPIA screening

No large-scale systematic monitoring and no special-category processing: the processing is
household-scale, on the operator's own hardware, and the controller is the operator. A DPIA is not
indicated. This note records that the screening was carried out.

## 8. Security

See the [Security page](https://doimus.com/security). Relevant to this record: bcrypt-stored PIN,
AES-256-GCM for secrets at rest, SHA-256-only refresh tokens, per-plugin sandbox. Note the hub
serves plaintext HTTP/WS on the LAN by design — terminate TLS at a reverse proxy if it is ever
exposed beyond the local network.
