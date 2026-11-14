package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync/atomic"

	"github.com/nktauserum/catwire/client/config"
	"github.com/nktauserum/catwire/common/crypto"
	"github.com/nktauserum/catwire/common/interface/tun"
	"github.com/nktauserum/catwire/common/models"
	"github.com/nktauserum/catwire/common/protocol"
	"github.com/nktauserum/catwire/common/session"
	"golang.org/x/sys/unix"
)

type client struct {
	conn   *net.UDPConn
	tunnel *tun.TUN
	cipher *crypto.Cipher

	session                         atomic.Pointer[session.Session] // should be initialized before the start of workers
	receiveCounter, transmitCounter atomic.Uint64
}

type buffer struct {
	incomingAddr *net.UDPAddr
	size         int
	payload      [protocol.MaxPayloadSize]byte
}

func (c *client) receive() {
	pool := models.CreatePool[buffer]()
	ch := make(chan uint32, 1024)

	for range runtime.NumCPU() {
		go func() {
			for idx := range ch {
				buf := pool.Get(idx)

				header := protocol.Header{
					Flags:     binary.BigEndian.Uint32(buf.payload[0:4]),
					PeerIndex: binary.BigEndian.Uint32(buf.payload[4:8]),
					Counter:   binary.BigEndian.Uint64(buf.payload[8:16]),
					Nonce:     buf.payload[16:protocol.HeaderSize],
				}

				var e bool
				if header.Flags&protocol.F_HANDSHAKE != 0 {
					log.Println("Receive: Handshake response")

					if buf.size != protocol.HeaderSize+protocol.HandshakeSize {
						pool.Release(idx)
						continue
					}

					session := *c.session.Load()
					session.ReceiveKey, session.TransmitKey, e = c.cipher.GenerateClientKeys(buf.payload[protocol.HeaderSize:])
					if e {
						pool.Release(idx)
						continue
					}
					session.PeerIndex = header.PeerIndex

					session.Active = true
					copy(session.PublicKey[:], buf.payload[protocol.HeaderSize:])

					c.session.Store(&session)

				} else if header.Flags&protocol.F_DATA != 0 {
					session := c.session.Load()
					if !session.Active {
						pool.Release(idx)
						continue
					}

					var outBuf buffer
					decrypted, e := session.Decrypt(outBuf.payload[:], buf.payload[:buf.size])
					if e {
						pool.Release(idx)
						continue
					}

					c.tunnel.Write(outBuf.payload[:decrypted]) // TODO: add internal routing
					c.receiveCounter.Add(1)
				}

				pool.Release(idx)
			}
		}()
	}

	log.Printf("Receive loop started: %v workers", runtime.NumCPU())

	var err error
	var hint uint32
	for {
		idx := pool.Acquire(hint)
		buf := pool.Get(idx)
		hint += 1

		buf.size, buf.incomingAddr, err = c.conn.ReadFromUDP(buf.payload[:])
		if err != nil {
			pool.Release(idx)
			continue
		}

		if buf.size <= protocol.HeaderSize {
			pool.Release(idx)
			continue
		}

		ch <- idx
	}
}

func (c *client) transmit() {
	pool := models.CreatePool[buffer]()
	ch := make(chan uint32, 1024)

	for range runtime.NumCPU() {
		go func() {
			for idx := range ch {
				buf := pool.Get(idx)

				session := *c.session.Load()
				if !session.Active {
					pool.Release(idx)
					continue
				}

				var outBuf buffer
				binary.BigEndian.PutUint32(outBuf.payload[0:4], protocol.F_DATA)
				binary.BigEndian.PutUint32(outBuf.payload[4:8], session.PeerIndex)
				binary.BigEndian.PutUint64(outBuf.payload[8:16], c.transmitCounter.Add(1)-1)
				crypto.RandomBytes(outBuf.payload[16:protocol.HeaderSize])

				encrypted, e := session.Encrypt(outBuf.payload[:], buf.payload[:buf.size])
				if e {
					pool.Release(idx)
					continue
				}

				pool.Release(idx)

				c.conn.WriteToUDP(outBuf.payload[:encrypted+uint64(protocol.HeaderSize)], session.PublicAddr)
			}
		}()
	}

	log.Printf("Transmit loop started: %v workers", runtime.NumCPU())

	var err error
	var hint uint32
	for {
		idx := pool.Acquire(hint)
		buf := pool.Get(idx)
		hint += 1

		buf.size, err = c.tunnel.Read(buf.payload[:])
		if err != nil {
			pool.Release(idx)
			continue
		}

		ch <- idx
	}
}

func (c *client) handshake() {
	var buf [protocol.HeaderSize + protocol.HandshakeSize]byte

	binary.BigEndian.PutUint32(buf[0:4], protocol.F_HANDSHAKE)
	copy(buf[protocol.HeaderSize:], c.cipher.PublicKey[:])

	addr := c.session.Load().PublicAddr
	c.conn.WriteToUDP(buf[:], addr)

	log.Printf("Dialing to %v...\n", addr)
}

func main() {
	if len(os.Args) <= 1 {
		log.Fatalln("pls provide a config")
	}

	e := crypto.Init()
	if e {
		log.Fatalln("error initializing crypto")
	}

	conf, err := config.ParseConfig(os.Args[1])
	if err != nil {
		log.Fatalln(err)
	}

	cipher, e := crypto.CreateCipher(conf.Seed)
	if e {
		log.Fatalln(err)
	}

	addr, err := net.ResolveUDPAddr("udp", ":0")
	if err != nil {
		log.Fatalln(err)
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		log.Fatalf("error listening: %v\n", err)
	}
	defer conn.Close()

	tunnel, err := tun.CreateTUN("cw0")
	if err != nil {
		log.Fatalf("error creating TUN: %v\n", err)
	}

	cmds := [][]string{
		{"ip", "link", "set", "cw0", "up"},
		{"ip", "addr", "add", conf.LocalAddr.String() + "/32", "dev", "cw0"},
		{"ip", "link", "set", "dev", "cw0", "mtu", "1420"},
		{"ip", "route", "replace", "10.0.5.0/24", "dev", "cw0"},
	}

	if conf.ForwardAll {
		serverIP, _, err := net.SplitHostPort(conf.ServerAddr.String())
		if err != nil {
			log.Fatalf("Error parsing server address, check it: %v\n", err)
		}

		rules := [][]string{
			{"ip", "route", "add", "default", "dev", "cw0", "table", "100"},
			{"ip", "rule", "add", "priority", "100", "to", serverIP, "lookup", "main"},
			{"ip", "rule", "add", "priority", "200", "lookup", "100"},
			{"ip", "rule", "add", "priority", "111", "to", "172.16.0.0/12", "lookup", "main"},
			{"ip", "rule", "add", "priority", "112", "to", "192.168.0.0/16", "lookup", "main"},
		}

		cmds = append(cmds, rules...)
	}

	for _, cmd := range cmds {
		out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
		if err != nil {
			log.Printf("Failed to run %v: %v, output: %s", cmd, err, string(out))
		}
	}

	c := client{conn: conn, tunnel: tunnel, cipher: cipher}

	session := &session.Session{
		Active:     false,
		PublicAddr: &conf.ServerAddr, // TODO: add local address
		LocalAddr:  conf.LocalAddr,
	}

	c.session.Store(session)

	go c.handshake()
	go c.receive()
	go c.transmit()

	term := make(chan os.Signal, 1)

	signal.Notify(term, unix.SIGTERM)
	signal.Notify(term, os.Interrupt)

	select {
	case <-term:
	}

	fmt.Println("\nShutdown")

	if !conf.ForwardAll {
		return
	}

	cmds = [][]string{
		{"ip", "rule", "del", "priority", "112"},
		{"ip", "rule", "del", "priority", "111"},
		{"ip", "rule", "del", "priority", "200"},
		{"ip", "rule", "del", "priority", "100"},
	}

	for _, cmd := range cmds {
		out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
		if err != nil {
			log.Printf("Failed to run %v: %v, output: %s", cmd, err, string(out))
		}
	}
}
