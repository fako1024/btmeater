# btmeater
Data access and management of bluetooth-based MEATER® smart meat thermometers

## Read-only MQTT (BLE to MQTT 0.3.0)

`btmeater.New()` still uses local GATT. With `WithMQTT`, Home Assistant selects
and polls the probe by MAC. The Go process needs no Bluetooth adapter or BLE
permissions. Omit `WithDevice`, `WithDeviceID` and `WithDeviceName`.

```go
probe, err := btmeater.New(btmeater.WithMQTT(btmeater.MQTTConfig{
    BrokerURL: "ssl://broker.example.org:8883",
    Username:  os.Getenv("MQTT_USER"),
    Password:  os.Getenv("MQTT_PASSWORD"),
}))
if err != nil { return err }
defer probe.Close()

for {
    select {
    case <-ctx.Done():
        return ctx.Err()
    case <-time.After(3 * time.Second):
        if sample, err := probe.ReadData(); err == nil {
            log.Println(sample.TimeStamp, sample)
        }
    }
}
```

Connections and retries run in the background. Use `CAFile` for additional PEM
roots or `tcp://host:1883` for plaintext. Each instance gets a random client ID
unless you supply a unique `ClientID`. Give each probe a separate `TopicPrefix`
(default `ble/meater`). Clear retained metadata before reassigning a prefix.

`ReadData` never sends a request. It returns a copy with the original receipt
time, so compare `TimeStamp` to avoid counting the same sample twice. Until a
live temperature arrives, after disconnect, or on expiry it returns
`btmeater.ErrUnavailable`. Battery and probe info remain last known. A retained
`true` alone cannot establish a live connection. `MaxSampleAge` defaults to 15 s
for a 3 s poll. Allow for read time and missed polls, e.g. use `3 * time.Minute`
for a 60 s HA delay. Only the GATT profile used by this package is supported.
