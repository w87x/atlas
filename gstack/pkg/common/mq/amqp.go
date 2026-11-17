package mq

import (
	"encoding/json"
	"fmt"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/gstack/gstack/pkg/common/logx"
	"github.com/gstack/gstack/pkg/common/uuids"
)

const OsloVersion = "2.0"

type Client struct {
	conn *amqp.Connection
	url  string
}

func New(url string) (*Client, error) {
	if url == "" {
		return nil, fmt.Errorf("amqp url empty")
	}
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, err
	}
	return &Client{conn: conn, url: url}, nil
}

func NewFromConfig(url string) *Client {
	if url == "" {
		return nil
	}
	c, err := New(url)
	if err != nil {
		logx.Warn("rabbitmq unavailable, notifications disabled", "err", err)
		return nil
	}
	return c
}

func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	return c.conn.Close()
}

func (c *Client) channel() (*amqp.Channel, error) {
	if c == nil || c.conn == nil {
		return nil, fmt.Errorf("amqp client nil")
	}
	return c.conn.Channel()
}

func (c *Client) ensureExchange(ch *amqp.Channel, name string) error {
	return ch.ExchangeDeclare(name, "topic", true, false, false, false, nil)
}

// Publish publishes body to a durable topic exchange, oslo-style.
func (c *Client) Publish(exchange, key string, body []byte) error {
	ch, err := c.channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err := c.ensureExchange(ch, exchange); err != nil {
		return err
	}
	return ch.Publish(exchange, key, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		Timestamp:    time.Now(),
		Body:         body,
	})
}

// Consume declares a durable queue bound to the service exchange and returns deliveries.
func (c *Client) Consume(queue, exchange, routingKey string) (<-chan amqp.Delivery, error) {
	ch, err := c.channel()
	if err != nil {
		return nil, err
	}
	if err := c.ensureExchange(ch, exchange); err != nil {
		return nil, err
	}
	if _, err := ch.QueueDeclare(queue, true, false, false, false, nil); err != nil {
		return nil, err
	}
	if err := ch.QueueBind(queue, routingKey, exchange, false, nil); err != nil {
		return nil, err
	}
	return ch.Consume(queue, "", false, false, false, false, nil)
}

// EncodeNotification wraps a payload in the oslo notification format.
func EncodeNotification(eventType, publisherID string, payload any, priority string) []byte {
	if priority == "" {
		priority = "info"
	}
	now := time.Now().UTC().Format("2006-01-02 15:04:05.000000")
	inner := map[string]any{
		"message_id":  uuids.UUID(),
		"publisher_id": publisherID,
		"event_type":  eventType,
		"priority":    priority,
		"event_time":  now,
		"payload":     payload,
	}
	return encodeEnvelope(inner)
}

// EncodeRPC encodes an oslo.messaging cast payload.
func EncodeRPC(method string, args map[string]any, context map[string]any, msgID, replyQ string) []byte {
	inner := map[string]any{
		"_unique_id": uuids.UUID(),
		"method":     method,
		"args":       args,
	}
	if msgID != "" {
		inner["_msg_id"] = msgID
	}
	if replyQ != "" {
		inner["_reply_q"] = replyQ
	}
	for k, v := range context {
		inner["_context_"+k] = v
	}
	return encodeEnvelope(inner)
}

func encodeEnvelope(inner map[string]any) []byte {
	raw, _ := json.Marshal(inner)
	env := map[string]any{
		"oslo.version": OsloVersion,
		"oslo.message": string(raw),
	}
	out, _ := json.Marshal(env)
	return out
}

func DecodeEnvelope(body []byte) (map[string]any, error) {
	var env struct {
		Version string `json:"oslo.version"`
		Message string `json:"oslo.message"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, err
	}
	if env.Message == "" {
		return nil, fmt.Errorf("not an oslo envelope")
	}
	var inner map[string]any
	if err := json.Unmarshal([]byte(env.Message), &inner); err != nil {
		return nil, err
	}
	return inner, nil
}

// Notify publishes a notification if the client is configured; never fatal.
func (c *Client) Notify(service, eventType, publisherID string, payload any, priority string) {
	if c == nil {
		return
	}
	body := EncodeNotification(eventType, publisherID, payload, priority)
	key := "notifications." + priorityBranch(priority)
	if err := c.Publish(service, key, body); err != nil {
		logx.Warn("notification publish failed", "err", err, "event", eventType)
	}
}

func priorityBranch(p string) string {
	switch p {
	case "error":
		return "error"
	case "debug", "audit", "sample":
		return p
	default:
		return "info"
	}
}
