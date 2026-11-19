package mempool

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/go-zeromq/zmq4"
	"github.com/metaid/utxo_indexer/config"
	"github.com/metaid/utxo_indexer/storage"
)

// ZMQClient represents a ZeroMQ client for listening to mempool events sent by Bitcoin nodes
type ZMQClient struct {
	// ZMQ connection address, e.g. "tcp://127.0.0.1:28332"
	address string

	// List of topics to listen to, e.g. "rawtx", "hashtx", etc.
	topics []string

	// Context control
	ctx    context.Context
	cancel context.CancelFunc

	// Wait for all goroutines to finish
	wg sync.WaitGroup

	// Connection and reconnection interval
	reconnectInterval time.Duration

	// Handler mapping, each topic corresponds to a handler function
	handlers map[string]MessageHandler

	// onReconnect fires after every re-connection (never after the first
	// dial). Transactions announced during a disconnection gap are lost to
	// ZMQ, so the callback re-ingests the node's current mempool to close
	// the gap; without it, misses stayed missing until they confirmed.
	onReconnect   func()
	connectedOnce bool
}

// MessageHandler is the function type for handling ZMQ messages
type MessageHandler func(topic string, data []byte) error

// NewZMQClient creates a new ZMQ client
func NewZMQClient(address []string, _ *storage.SimpleDB) []*ZMQClient {
	var result []*ZMQClient
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		// With no clients created nothing holds the cancel func, so
		// release the context instead of leaking it on Background.
		if len(result) == 0 {
			cancel()
		}
	}()
	for _, addr := range address {
		result = append(result, &ZMQClient{
			address:           addr,
			topics:            []string{},
			ctx:               ctx,
			cancel:            cancel,
			reconnectInterval: 5 * time.Second,
			handlers:          make(map[string]MessageHandler),
		})
	}
	return result
}

// AddTopic adds a topic to listen to and its handler
func (c *ZMQClient) AddTopic(topic string, handler MessageHandler) {
	// Ensure topic is not duplicated
	for _, t := range c.topics {
		if t == topic {
			return
		}
	}

	c.topics = append(c.topics, topic)
	c.handlers[topic] = handler
}

// SetReconnectCallback registers the function to run after every successful
// re-connection (the first dial is excluded: startup already re-ingests).
func (c *ZMQClient) SetReconnectCallback(fn func()) {
	c.onReconnect = fn
}

// Start starts listening to ZMQ messages
func (c *ZMQClient) Start() error {
	if len(c.topics) == 0 {
		return fmt.Errorf("No topics added, please use AddTopic to add topics to listen to")
	}

	log.Printf("Connecting to ZMQ server: %s", c.address)
	log.Printf("Listening to topics: %s", strings.Join(c.topics, ", "))

	// Start listening goroutine
	c.wg.Add(1)
	go c.listen()

	return nil
}

// Stop stops listening
func (c *ZMQClient) Stop() {
	c.cancel()
	c.wg.Wait()
	log.Println("ZMQ client stopped")
}

// listen is an internal method for listening to ZMQ messages
func (c *ZMQClient) listen() {
	defer c.wg.Done()

	log.Printf("Starting ZMQ client listener: %s", c.address)
	for {
		select {
		case <-c.ctx.Done():
			log.Println("Received stop signal, ZMQ client is shutting down...")
			return
		default:
			// Create a new socket. It must be closed on every exit path of
			// this iteration: a loop-level defer (the old code) only ran
			// when listen() returned and leaked one fd per reconnect until
			// process shutdown.
			socket := zmq4.NewSub(c.ctx)
			if err := socket.Dial(c.address); err != nil {
				log.Printf("Failed to connect to ZMQ server: %v, will retry in %v",
					err, c.reconnectInterval)
				socket.Close()
				time.Sleep(c.reconnectInterval)
				continue
			}

			// Subscribe to all topics
			for _, topic := range c.topics {
				if err := socket.SetOption(zmq4.OptionSubscribe, topic); err != nil {
					log.Printf("Failed to subscribe to topic %s: %v", topic, err)
					continue
				}
				log.Printf("Successfully subscribed to topic: %s", topic)
			}

			log.Printf("Successfully connected to ZMQ server: %s", c.address)
			if c.onReconnect != nil && c.connectedOnce {
				// Bounded re-ingest of the node's current mempool closes the
				// gap left by transactions announced while disconnected.
				go c.onReconnect()
			}
			c.connectedOnce = true

			// Receive message loop
			c.receiveMessages(socket)
			socket.Close()

			// If receiveMessages returns, the connection is broken or an error occurred, reconnect
			log.Printf("ZMQ connection lost, will reconnect in %v second", config.GlobalConfig.ZmqReconnectInterval)
			time.Sleep(time.Second * time.Duration(config.GlobalConfig.ZmqReconnectInterval))
		}
	}
}

// receiveMessages receives and processes ZMQ messages
func (c *ZMQClient) receiveMessages(socket zmq4.Socket) {
	for {
		select {
		case <-c.ctx.Done():
			return
		default:
			// Receive message
			msg, err := socket.Recv()
			if err != nil {
				log.Printf("Failed to receive message: %v", err)
				return
			}

			// Ensure message has at least two parts: topic and data
			if len(msg.Frames) < 2 {
				log.Printf("Received message with incorrect format: %v", msg)
				continue
			}

			// First frame is topic
			topic := string(msg.Frames[0])

			// Find corresponding handler
			handler, ok := c.handlers[topic]
			if !ok {
				log.Printf("Received message for unknown topic: %s", topic)
				continue
			}

			// Call handler to process message
			if err := handler(topic, msg.Frames[1]); err != nil {
				log.Printf("Failed to process message [%s]: %v", topic, err)
			}
		}
	}
}

// min returns the smaller of two integers
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
