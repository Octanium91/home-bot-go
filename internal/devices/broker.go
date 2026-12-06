package devices

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Broker is where the MQTT broker is and how the bot logs in. The owner
// gives it as one address: mqtt://user:password@host:1883 (mqtts:// for
// TLS).
type Broker struct {
	// Server is what the client dials: tcp://host:port or ssl://host:port.
	Server   string
	Host     string
	User     string
	Password string
}

// DefaultPort is the port of MQTT without TLS; DefaultTLSPort with it.
const (
	DefaultPort    = "1883"
	DefaultTLSPort = "8883"
)

// ErrBroker is an address of the broker the bot does not understand.
var ErrBroker = errors.New("devices: bad broker address")

// ParseBroker reads the address of the broker.
func ParseBroker(s string) (Broker, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Host == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" {
		return Broker{}, ErrBroker
	}
	scheme, port := "tcp", DefaultPort
	switch u.Scheme {
	case "mqtt", "tcp":
	case "mqtts", "ssl", "tls":
		scheme, port = "ssl", DefaultTLSPort
	default:
		return Broker{}, ErrBroker
	}
	host := u.Hostname()
	if host == "" {
		return Broker{}, ErrBroker
	}
	if p := u.Port(); p != "" {
		port = p
	}
	b := Broker{Server: scheme + "://" + net.JoinHostPort(host, port), Host: net.JoinHostPort(host, port)}
	if u.User != nil {
		b.User = u.User.Username()
		b.Password, _ = u.User.Password()
	}
	return b, nil
}

// Name renders the broker without its password: "user@host:port".
func (b Broker) Name() string {
	if b.User == "" {
		return b.Host
	}
	return b.User + "@" + b.Host
}

// Conn is a connection to the broker: it reconnects by itself.
type Conn interface {
	// Publish sends payload at QoS 1.
	Publish(topic string, retain bool, payload []byte) error
	// Close says offline (retained) on TopicBotStatus and disconnects.
	Close()
}

// Handlers are what a connection calls: after every (re)connection, when
// the connection is lost, for every message on TopicDevices.
type Handlers struct {
	Connected func()
	Lost      func(error)
	Message   func(topic string, payload []byte)
}

// Dialer opens a connection; it returns at once and keeps trying.
type Dialer func(b Broker, clientID string, h Handlers) (Conn, error)

// publishTimeout bounds one publish.
const publishTimeout = 10 * time.Second

// pahoConn is a Conn of the Eclipse Paho client.
type pahoConn struct{ c mqtt.Client }

// Dial connects with the Eclipse Paho client: the bot's last will is
// offline on TopicBotStatus, it subscribes to TopicDevices after every
// connection.
func Dial(b Broker, clientID string, h Handlers) (Conn, error) {
	opts := mqtt.NewClientOptions().
		AddBroker(b.Server).
		SetClientID(clientID).
		SetUsername(b.User).
		SetPassword(b.Password).
		SetCleanSession(true).
		SetOrderMatters(false).
		SetKeepAlive(30*time.Second).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(15*time.Second).
		SetMaxReconnectInterval(2*time.Minute).
		SetWill(TopicBotStatus, StatusOffline, 1, true)
	message := func(_ mqtt.Client, m mqtt.Message) {
		if h.Message != nil {
			h.Message(m.Topic(), m.Payload())
		}
	}
	opts.SetDefaultPublishHandler(message)
	opts.SetOnConnectHandler(func(c mqtt.Client) {
		t := c.Subscribe(TopicDevices, 1, message)
		go func() {
			if !t.WaitTimeout(publishTimeout) || t.Error() != nil {
				if h.Lost != nil {
					h.Lost(fmt.Errorf("devices: subscribe: %v", t.Error()))
				}
				return
			}
			if h.Connected != nil {
				h.Connected()
			}
		}()
	})
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		if h.Lost != nil {
			h.Lost(err)
		}
	})
	c := mqtt.NewClient(opts)
	c.Connect() // ConnectRetry: it keeps trying in the background.
	return &pahoConn{c: c}, nil
}

// Publish implements Conn.
func (p *pahoConn) Publish(topic string, retain bool, payload []byte) error {
	t := p.c.Publish(topic, 1, retain, payload)
	if !t.WaitTimeout(publishTimeout) {
		return errors.New("devices: publish timed out")
	}
	return t.Error()
}

// Close implements Conn.
func (p *pahoConn) Close() {
	if p.c.IsConnectionOpen() {
		_ = p.Publish(TopicBotStatus, true, []byte(StatusOffline))
	}
	p.c.Disconnect(500)
}
