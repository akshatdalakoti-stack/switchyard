package events

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/segmentio/kafka-go"
)

// KafkaPublisher publishes to one Kafka topic with acks from all in-sync
// replicas, hashing the message key to pick the partition so that every
// event of one payment lands on the same partition, in order.
type KafkaPublisher struct {
	w         *kafka.Writer
	transport *kafka.Transport
}

// NewKafkaPublisher returns a publisher for topic.
//
// Each publisher gets its own transport instead of kafka-go's shared
// default. The shared transport caches cluster metadata for several seconds,
// so a topic created after the cache was filled is reported as "Unknown
// Topic Or Partition" until the next refresh.
func NewKafkaPublisher(brokers []string, topic string) *KafkaPublisher {
	tr := &kafka.Transport{DialTimeout: 5 * time.Second, MetadataTopics: []string{topic}}
	return &KafkaPublisher{transport: tr, w: &kafka.Writer{
		Transport:              tr,
		Addr:                   kafka.TCP(brokers...),
		Topic:                  topic,
		Balancer:               &kafka.Hash{},
		RequiredAcks:           kafka.RequireAll,
		AllowAutoTopicCreation: false,
		BatchTimeout:           5 * time.Millisecond,
		WriteTimeout:           10 * time.Second,
		MaxAttempts:            3,
	}}
}

// Publish implements Publisher.
func (p *KafkaPublisher) Publish(ctx context.Context, msgs []Message) error {
	km := make([]kafka.Message, len(msgs))
	for i, m := range msgs {
		km[i] = kafka.Message{Key: m.Key, Value: m.Value}
		for k, v := range m.Headers {
			km[i].Headers = append(km[i].Headers, kafka.Header{Key: k, Value: []byte(v)})
		}
	}
	err := p.w.WriteMessages(ctx, km...)
	if errors.Is(err, kafka.MessageSizeTooLarge) {
		return &PermanentError{Err: err}
	}
	return err
}

// Close flushes and closes the writer and its connections.
func (p *KafkaPublisher) Close() error {
	err := p.w.Close()
	p.transport.CloseIdleConnections()
	return err
}

// EnsureTopic creates topic with the given partition count if it does not
// exist. Auto-creation is disabled on the broker, so a mistyped topic name
// fails loudly instead of silently creating a one-partition topic.
func EnsureTopic(ctx context.Context, brokers []string, topic string, partitions int) error {
	conn, err := (&kafka.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", brokers[0])
	if err != nil {
		return fmt.Errorf("kafka: dial %s: %w", brokers[0], err)
	}
	defer conn.Close()
	controller, err := conn.Controller()
	if err != nil {
		return fmt.Errorf("kafka: find controller: %w", err)
	}
	cc, err := (&kafka.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp",
		net.JoinHostPort(controller.Host, strconv.Itoa(controller.Port)))
	if err != nil {
		return fmt.Errorf("kafka: dial controller: %w", err)
	}
	defer cc.Close()
	err = cc.CreateTopics(kafka.TopicConfig{Topic: topic, NumPartitions: partitions, ReplicationFactor: 1})
	if err != nil && !errors.Is(err, kafka.TopicAlreadyExists) {
		return fmt.Errorf("kafka: create topic %s: %w", topic, err)
	}
	return waitForLeaders(ctx, conn, topic, partitions)
}

// waitForLeaders blocks until every partition of topic has a leader.
// CreateTopics returns before leaders are elected; publishing in that window
// fails with "Unknown Topic Or Partition".
func waitForLeaders(ctx context.Context, conn *kafka.Conn, topic string, partitions int) error {
	deadline := time.Now().Add(15 * time.Second)
	for {
		parts, err := conn.ReadPartitions(topic)
		if err == nil && len(parts) >= partitions {
			ready := true
			for _, p := range parts {
				ready = ready && p.Leader.Host != ""
			}
			if ready {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("kafka: topic %s partitions have no leader after 15s (last error: %v)", topic, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// PingKafka checks that a broker answers (health check).
func PingKafka(ctx context.Context, brokers []string) error {
	conn, err := (&kafka.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", brokers[0])
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Brokers()
	return err
}
