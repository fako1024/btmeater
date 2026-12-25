package btmeater

import (
	"net"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/stretchr/testify/require"
)

type bridge struct {
	*testing.T
	*Meater
	ln     *net.TCPListener
	conn   net.Conn
	states chan ConnectionStatus
	prefix string
}

func setup(t *testing.T, prefix string, age time.Duration) *bridge {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	cfg := MQTTConfig{BrokerURL: "tcp://" + ln.Addr().String(), TopicPrefix: prefix, MaxSampleAge: age}
	f, err := New(WithMQTT(cfg), WithLogger(&NullLogger{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })

	if prefix == "" {
		prefix = "ble/meater"
	}

	b := &bridge{T: t, Meater: f, ln: ln, states: make(chan ConnectionStatus, 16), prefix: prefix + "/"}
	f.SetStateChangeChannel(b.states)

	return b
}

func (b *bridge) read() packets.ControlPacket {
	p, err := packets.ReadPacket(b.conn)
	require.NoError(b.T, err)

	return p
}

func (b *bridge) accept() string {
	require.NoError(b.T, b.ln.SetDeadline(time.Now().Add(3*time.Second)))
	c, err := b.ln.Accept()
	require.NoError(b.T, err)
	b.Cleanup(func() { _ = c.Close() })
	b.conn = c
	require.NoError(b.T, c.SetDeadline(time.Now().Add(4*time.Second)))
	p := b.read().(*packets.ConnectPacket)
	require.True(b.T, p.CleanSession)
	require.Equal(b.T, byte(4), p.ProtocolVersion)
	require.NotEmpty(b.T, p.ClientIdentifier)

	return p.ClientIdentifier
}

func (b *bridge) subscribe() string {
	id := b.accept()
	require.NoError(b.T, packets.NewControlPacket(packets.Connack).Write(b.conn))
	sub := b.read().(*packets.SubscribePacket)
	p := b.prefix
	require.ElementsMatch(b.T, []string{p + "connected", p + "battery", p + "temperature", p + "info/model", p + "info/software", p + "info/manufacturer", p + "info/firmware"}, sub.Topics)
	require.Equal(b.T, make([]byte, 7), sub.Qoss)

	ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
	ack.MessageID = sub.MessageID
	ack.ReturnCodes = sub.Qoss
	require.NoError(b.T, ack.Write(b.conn))

	return id
}

func (b *bridge) send(topic string, data []byte, retain bool) {
	p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	p.TopicName, p.Payload, p.Retain = b.prefix+topic, data, retain
	require.NoError(b.T, p.Write(b.conn))
}

func (b *bridge) state(want State) {
	b.Helper()

	select {
	case s := <-b.states:
		require.Equal(b.T, want, s.State)
	case <-time.After(3 * time.Second):
		b.Fatalf("missing %v", want)
	}
}

func (b *bridge) unavailable() {
	b.Helper()
	_, err := b.ReadData()
	require.ErrorIs(b.T, err, ErrUnavailable)
	require.Equal(b.T, StateDisconnected, b.ConnectionStatus().State)
}

func TestMQTT(t *testing.T) {
	b := setup(t, "", 0)
	b.unavailable()
	id := b.subscribe()
	raw := []byte{0, 1, 80, 0, 45, 0, 0, 0}
	battery := []byte{7, 0}

	b.send("connected", []byte("false"), true)
	b.send("connected", []byte("true"), true)
	b.send("temperature", raw, true)
	b.send("battery", battery, true)
	b.send("info/manufacturer", []byte("A\x00B"), true)
	b.send("info/firmware", []byte("v1_42"), true)
	b.send("info/software", []byte("soft"), true)
	b.send("info/model", []byte("probe"), true)
	require.Eventually(t, func() bool { return b.ProbeInfo().Model == "probe" }, time.Second, time.Millisecond)
	b.unavailable()

	info := ProbeInfo{Manufacturer: "A\x00B", Model: "probe", FirmwareVersion: "v1", ID: 42, SoftwareVersion: "soft"}
	require.Equal(t, info, b.ProbeInfo())
	b.send("temperature", raw, false)
	b.state(StateConnected)
	point, err := b.ReadData()
	require.NoError(t, err)
	want, err := parseTemperatureData(raw)
	require.NoError(t, err)

	want.TimeStamp = point.TimeStamp
	require.Equal(t, want, point)
	point.TemperatureTip++

	b.send("connected", []byte("true"), false)
	b.send("temperature", raw[:7], false)
	b.send("temperature", make([]byte, 9), false)
	b.send("battery", battery[:1], true)
	b.send("info/firmware", []byte("bad_x"), true)
	b.send("info/software", []byte("next"), false)
	require.Eventually(t, func() bool { return b.ProbeInfo().SoftwareVersion == "next" }, time.Second, time.Millisecond)

	again, err := b.ReadData()
	require.NoError(t, err)
	require.Equal(t, want, again)
	b.send("temperature", raw, false)
	require.Eventually(t, func() bool { p, e := b.ReadData(); return e == nil && p.TimeStamp.After(again.TimeStamp) }, time.Second, time.Millisecond)
	b.send("connected", []byte("false"), false)
	b.state(StateDisconnected)
	b.unavailable()

	info.SoftwareVersion = "next"
	require.Equal(t, info, b.ProbeInfo())
	require.Equal(t, parseBatteryLevel(battery), b.BatteryLevelRaw())
	require.Equal(t, 70.0, b.BatteryLevel())
	b.send("temperature", raw, false)
	b.state(StateConnected)
	require.NoError(t, b.conn.Close())
	b.state(StateDisconnected)
	b.unavailable()
	require.Equal(t, id, b.subscribe())
	b.send("connected", []byte("true"), true)
	b.send("temperature", raw, false)
	b.state(StateConnected)
	require.NoError(t, b.Close())
	require.IsType(t, &packets.DisconnectPacket{}, b.read())
	b.unavailable()
}

func TestMQTTExpiry(t *testing.T) {
	a := setup(t, "a", 100*time.Millisecond)
	b := setup(t, "b", 0)
	require.NotEqual(t, a.subscribe(), b.subscribe())
	a.send("temperature", make([]byte, 8), false)
	a.state(StateConnected)
	b.unavailable()
	a.state(StateDisconnected)
	a.unavailable()
}

func TestMQTTClose(t *testing.T) {
	b := setup(t, "", 0)
	b.accept() // CONNACK pending

	done := make(chan error, 8)
	for i := 0; i < cap(done); i++ {
		go func() { done <- b.Close() }()
	}

	for i := 0; i < cap(done); i++ {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("Close blocked")
		}
	}
}

func TestMQTTConfig(t *testing.T) {
	cfg := MQTTConfig{BrokerURL: "tcp://localhost:1883", ClientID: "test"}
	for _, opt := range []func(*Meater){WithDevice(nil), WithDeviceID(""), WithDeviceName("MEATER")} {
		_, err := New(opt, WithMQTT(cfg))
		require.Error(t, err)
	}

	b, err := configure(cfg)
	require.NoError(t, err)
	require.Equal(t, 15*time.Second, b.cfg.MaxSampleAge)
	cfg.TopicPrefix = "probe/+"
	_, err = New(WithMQTT(cfg))
	require.Error(t, err)
}

func TestMQTTBlockedHandler(t *testing.T) {
	b := setup(t, "", 0)
	id := b.subscribe()
	_, err := New(WithMQTT(MQTTConfig{BrokerURL: "tcp://" + b.ln.Addr().String(), ClientID: id}))
	require.Error(t, err)

	entered := make(chan struct{})

	release := make(chan struct{})
	defer close(release)

	b.SetStateChangeHandler(func(s ConnectionStatus) {
		if s.State == StateConnected {
			_ = b.ProbeInfo()

			close(entered)
			<-release
		}
	})
	b.send("temperature", make([]byte, 8), false)

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler blocked")
	}

	b.send("connected", []byte("false"), false)
	require.Eventually(t, func() bool { return b.ConnectionStatus().State == StateDisconnected }, time.Second, time.Millisecond)
	require.NoError(t, b.Close())
}
