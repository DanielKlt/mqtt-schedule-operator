// Package mqtt talks to zigbee2mqtt through an MQTT broker: it publishes device
// commands and keeps the last state each device reported.
package mqtt

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/go-logr/logr"

	"github.com/danielklt/mqtt-schedule-operator/internal/schedule"
)

const publishTimeout = 10 * time.Second

// DeviceState is the part of a zigbee2mqtt device state the operator cares about.
type DeviceState struct {
	Schedule   schedule.Week
	SystemMode string
	// State is the on/off state of a switch or plug ("ON"/"OFF"), empty for TRVs.
	State    string
	LastSeen time.Time
}

// Config holds the broker connection settings.
type Config struct {
	Broker    string // e.g. tcp://mosquitto.home-system.svc.cluster.local:1883
	Username  string
	Password  string
	ClientID  string
	BaseTopic string // zigbee2mqtt base_topic, usually "zigbee2mqtt"
}

// Client publishes zigbee2mqtt commands and caches device states.
type Client struct {
	cfg  Config
	log  logr.Logger
	conn paho.Client

	mu     sync.RWMutex
	states map[string]DeviceState

	// OnState is called with the device name after each state update. Set it before Connect.
	OnState func(device string)
}

// New creates a client; call Connect to start it.
func New(cfg Config, log logr.Logger) *Client {
	if cfg.BaseTopic == "" {
		cfg.BaseTopic = "zigbee2mqtt"
	}
	return &Client{cfg: cfg, log: log, states: map[string]DeviceState{}}
}

// Connect connects to the broker and keeps reconnecting in the background.
// It returns once the first connection attempt finished or timed out.
func (c *Client) Connect() error {
	opts := paho.NewClientOptions().
		AddBroker(c.cfg.Broker).
		SetClientID(c.cfg.ClientID).
		SetUsername(c.cfg.Username).
		SetPassword(c.cfg.Password).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetMaxReconnectInterval(time.Minute).
		SetOnConnectHandler(func(conn paho.Client) {
			c.log.Info("connected to MQTT broker", "broker", c.cfg.Broker)
			// Re-subscribe on every (re)connect; clean sessions drop subscriptions.
			topic := c.cfg.BaseTopic + "/#"
			if t := conn.Subscribe(topic, 0, c.handle); t.WaitTimeout(publishTimeout) && t.Error() != nil {
				c.log.Error(t.Error(), "subscribe failed", "topic", topic)
			}
		}).
		SetConnectionLostHandler(func(_ paho.Client, err error) {
			c.log.Error(err, "lost connection to MQTT broker")
		})

	c.conn = paho.NewClient(opts)
	t := c.conn.Connect()
	if !t.WaitTimeout(30 * time.Second) {
		c.log.Info("MQTT broker not reachable yet, retrying in the background", "broker", c.cfg.Broker)
		return nil
	}
	return t.Error()
}

// Disconnect closes the connection.
func (c *Client) Disconnect() {
	if c.conn != nil {
		c.conn.Disconnect(250)
	}
}

// Ready is a healthz.Checker that fails while the broker connection is down.
func (c *Client) Ready(_ *http.Request) error {
	if c.conn == nil || !c.conn.IsConnectionOpen() {
		return errors.New("not connected to MQTT broker")
	}
	return nil
}

// SetDevice publishes a zigbee2mqtt set command for one device.
func (c *Client) SetDevice(device string, payload map[string]any) error {
	if c.conn == nil || !c.conn.IsConnectionOpen() {
		return errors.New("not connected to MQTT broker")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	topic := fmt.Sprintf("%s/%s/set", c.cfg.BaseTopic, device)
	t := c.conn.Publish(topic, 1, false, body)
	if !t.WaitTimeout(publishTimeout) {
		return fmt.Errorf("publish to %s timed out", topic)
	}
	return t.Error()
}

// State returns the last state the device reported, if any.
func (c *Client) State(device string) (DeviceState, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	s, ok := c.states[device]
	return s, ok
}

func (c *Client) handle(_ paho.Client, msg paho.Message) {
	device, ok := c.deviceFromTopic(msg.Topic())
	if !ok {
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(msg.Payload(), &payload); err != nil {
		return // not a JSON state message
	}

	state := DeviceState{Schedule: schedule.Week{}, LastSeen: time.Now()}
	found := false
	for _, d := range schedule.Days {
		if v, ok := payload["weekly_schedule_"+d.Long].(string); ok {
			state.Schedule[d.Long] = v
			found = true
		}
	}
	if mode, ok := payload["system_mode"].(string); ok {
		state.SystemMode = mode
		found = true
	}
	if st, ok := payload["state"].(string); ok {
		state.State = st
		found = true
	}
	if !found {
		return // not a TRV or plug, or a partial message without the fields we track
	}

	c.mu.Lock()
	if prev, ok := c.states[device]; ok {
		// Keep days the device did not report in this message.
		for day, v := range prev.Schedule {
			if _, ok := state.Schedule[day]; !ok {
				state.Schedule[day] = v
			}
		}
		if state.SystemMode == "" {
			state.SystemMode = prev.SystemMode
		}
		if state.State == "" {
			state.State = prev.State
		}
	}
	c.states[device] = state
	c.mu.Unlock()

	if c.OnState != nil {
		c.OnState(device)
	}
}

// deviceFromTopic maps "<base>/<friendly name>" to the friendly name and skips
// bridge topics and the /set, /get and /availability sub-topics.
func (c *Client) deviceFromTopic(topic string) (string, bool) {
	name, ok := strings.CutPrefix(topic, c.cfg.BaseTopic+"/")
	if !ok || name == "" || strings.HasPrefix(name, "bridge/") {
		return "", false
	}
	for _, suffix := range []string{"/set", "/get", "/availability"} {
		if strings.HasSuffix(name, suffix) || strings.Contains(name, suffix+"/") {
			return "", false
		}
	}
	return name, true
}
