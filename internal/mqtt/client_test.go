package mqtt

import (
	"testing"

	"github.com/go-logr/logr"
)

type fakeMsg struct {
	topic   string
	payload []byte
}

func (m fakeMsg) Duplicate() bool   { return false }
func (m fakeMsg) Qos() byte         { return 0 }
func (m fakeMsg) Retained() bool    { return false }
func (m fakeMsg) Topic() string     { return m.topic }
func (m fakeMsg) MessageID() uint16 { return 0 }
func (m fakeMsg) Payload() []byte   { return m.payload }
func (m fakeMsg) Ack()              {}

func TestDeviceFromTopic(t *testing.T) {
	c := New(Config{}, logr.Discard())
	cases := map[string]string{
		"zigbee2mqtt/living_room/heater":              "living_room/heater",
		"zigbee2mqtt/0xf044d3fffef66f48":              "0xf044d3fffef66f48",
		"zigbee2mqtt/bridge/state":                    "",
		"zigbee2mqtt/living_room/heater/set":          "",
		"zigbee2mqtt/living_room/heater/availability": "",
		"other/thing": "",
	}
	for topic, want := range cases {
		got, ok := c.deviceFromTopic(topic)
		if (want == "") == ok || got != want {
			t.Errorf("%s: want %q, got %q (ok=%v)", topic, want, got, ok)
		}
	}
}

func TestHandleMergesPartialStates(t *testing.T) {
	c := New(Config{}, logr.Discard())
	var notified []string
	c.OnState = func(d string) { notified = append(notified, d) }

	c.handle(nil, fakeMsg{"zigbee2mqtt/heater", []byte(`{"system_mode":"auto","weekly_schedule_monday":"00:00/17","weekly_schedule_tuesday":"00:00/18"}`)})
	c.handle(nil, fakeMsg{"zigbee2mqtt/heater", []byte(`{"weekly_schedule_monday":"00:00/19"}`)})
	c.handle(nil, fakeMsg{"zigbee2mqtt/plug", []byte(`{"state":"ON"}`)})

	s, ok := c.State("heater")
	if !ok {
		t.Fatal("no state for heater")
	}
	if s.Schedule["monday"] != "00:00/19" || s.Schedule["tuesday"] != "00:00/18" || s.SystemMode != "auto" {
		t.Errorf("unexpected merged state: %+v", s)
	}
	if _, ok := c.State("plug"); ok {
		t.Error("non-TRV devices should be ignored")
	}
	if len(notified) != 2 {
		t.Errorf("want 2 notifications, got %v", notified)
	}
}
