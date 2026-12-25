package btmeater

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrUnavailable means no fresh live MQTT temperature is available.
var ErrUnavailable = errors.New("no fresh MEATER temperature available over MQTT")

// MQTTConfig identifies one probe managed by BLE to MQTT 0.3.0.
type MQTTConfig struct {
	BrokerURL    string // tcp://host:port or ssl://host:port
	TopicPrefix  string // defaults to ble/meater
	ClientID     string // generated when empty
	Username     string
	Password     string
	CAFile       string        // additional PEM roots for ssl
	MaxSampleAge time.Duration // defaults to 15 seconds
}

// Reserve explicit IDs too: a duplicate would evict the other session.
var activeIDs sync.Map

type mqttCache struct {
	status  ConnectionStatus
	info    ProbeInfo
	point   DataPoint
	battery int
}

type mqttTransport struct {
	*broker
	cancel  context.CancelFunc
	stopped chan struct{}
	events  chan ConnectionStatus
	retries chan time.Duration
	timer   *time.Timer
	cache   mqttCache
	mu      sync.Mutex
	once    sync.Once
	closed  bool
}

func (f *Meater) startMQTT() (*Meater, error) {
	if f.localOption {
		return nil, errors.New("WithMQTT cannot be combined with local Bluetooth device options")
	}

	b, err := configure(*f.mqttConfig)
	if err != nil {
		return nil, err
	}

	if _, used := activeIDs.LoadOrStore(b.cfg.ClientID, struct{}{}); used {
		return nil, errors.New("MQTT client ID already in use")
	}

	ctx, cancel := context.WithCancel(context.Background())
	m := &mqttTransport{
		broker: b, cancel: cancel,
		stopped: make(chan struct{}),
		events:  make(chan ConnectionStatus, 16),
		retries: make(chan time.Duration, 1),
	}
	m.cache.status.State = StateDisconnected

	f.remote = m
	go f.deliver(ctx)
	go m.supervise(ctx)

	return f, nil
}

// A slow handler cannot delay packet processing, expiration or Close. Like the
// local channel, notifications are best effort; keep the latest on overflow.
func (f *Meater) deliver(ctx context.Context) {
	m := f.remote

	for {
		select {
		case <-ctx.Done():
			return
		case delay := <-m.retries:
			if f.logger != nil {
				f.logger.Warnf("MQTT session unavailable; reconnecting in %v", delay)
			}
		case status := <-m.events:
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				return
			}

			select {
			case f.stateChangeChan <- status:
			default:
			}

			fn := f.stateChangeHandler
			m.mu.Unlock()

			if fn != nil {
				fn(status)
			}
		}
	}
}

func (m *mqttTransport) setLocked(state State) {
	if m.cache.status.State == state {
		return
	}

	status := ConnectionStatus{State: state}

	m.cache.status = status
	select {
	case m.events <- status:
	default:
		select {
		case <-m.events:
		default:
		}

		m.events <- status
	}
}

func (m *mqttTransport) clearLocked() {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}

	m.cache.point = DataPoint{}
	m.setLocked(StateDisconnected)
}

func (m *mqttTransport) clear() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.clearLocked()
}

// Check the deadline on reads as well, in case the timer hasn't run yet.
func (m *mqttTransport) snapshot() mqttCache {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.cache.status.State == StateConnected && time.Since(m.cache.point.TimeStamp) >= m.cfg.MaxSampleAge {
		m.clearLocked()
	}

	return m.cache
}

func (m *mqttTransport) receive(msg message) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return
	}

	data := msg.payload
	switch msg.topic {
	case "connected":
		if string(data) == "false" {
			m.clearLocked()
		}
	case "temperature":
		point, err := parseTemperatureData(data)
		if err != nil {
			return
		}

		remaining := m.cfg.MaxSampleAge - time.Since(msg.at)
		if remaining <= 0 {
			return
		}

		point.TimeStamp = msg.at

		m.cache.point = *point
		if m.timer != nil {
			m.timer.Stop()
		}

		m.timer = time.AfterFunc(remaining, func() { m.snapshot() })
		m.setLocked(StateConnected)
	case "battery":
		if len(data) == 2 {
			m.cache.battery = parseBatteryLevel(data)
		}
	case "info/manufacturer":
		m.cache.info.Manufacturer = string(data)
	case "info/model":
		m.cache.info.Model = string(data)
	case "info/software":
		m.cache.info.SoftwareVersion = string(data)
	case "info/firmware":
		_ = m.cache.info.parseFirmware(data)
	}
}

func (m *mqttTransport) close() error {
	m.once.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.clearLocked()
		m.mu.Unlock()
		m.cancel()
		<-m.stopped
		activeIDs.Delete(m.cfg.ClientID)
	})

	return nil
}
