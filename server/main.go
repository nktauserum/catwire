package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
    "net/http"
    _ "net/http/pprof"
	"github.com/nktauserum/catwire/common/crypto"
	"github.com/nktauserum/catwire/common/interface/tun"
	"github.com/nktauserum/catwire/common/models"
	"github.com/nktauserum/catwire/common/protocol"
	"github.com/nktauserum/catwire/server/config"
	"github.com/nktauserum/catwire/server/routing"
	"golang.org/x/sys/unix"
)

type server struct {
	conn   *net.UDPConn
	tunnel *tun.TUN
	table  *routing.Table
	cipher *crypto.Cipher

	pool                *models.Pool[buffer]
	transmitQ, receiveQ []chan uint32
}

type buffer struct {
	incomingAddr *net.UDPAddr
	size         int
	payload      [protocol.MaxPayloadSize]byte
}

func main() {
	if len(os.Args) <= 1 {
		log.Fatalln("pls provide a config")
	}

	e := crypto.Init()
	if e {
		log.Fatalln("error initializing crypto")
	}

	c, err := config.ParseConfig(os.Args[1])
	if err != nil {
		log.Fatalln(err)
	}

	table := routing.CreateTable(c.Clients)
	cipher, e := crypto.CreateCipher(c.Seed)
	if e {
		log.Fatalln(err)
	}

	conn, err := net.ListenUDP("udp", &c.Address)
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
		{"ip", "addr", "add", "10.0.5.1/24", "dev", "cw0"},
		{"ip", "link", "set", "dev", "cw0", "mtu", "1420"},
		{"iptables", "-t", "nat", "-A", "POSTROUTING", "-o", "eth0", "-j", "MASQUERADE"},
		{"iptables", "-A", "FORWARD", "-i", "cw0", "-j", "ACCEPT"},
		{"iptables", "-A", "FORWARD", "-o", "cw0", "-j", "ACCEPT"},
		{"sysctl", "-w", "net.ipv4.ip_forward=1"},
	}

	for _, cmd := range cmds {
		out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
		if err != nil {
			log.Fatalf("Failed to run %v: %v, output: %s", cmd, err, string(out))
		}
	}

	pool := models.CreatePool[buffer]()
	receiveQ := make([]chan uint32, 0, runtime.NumCPU())
	transmitQ := make([]chan uint32, 0, runtime.NumCPU())

	s := server{conn, tunnel, table, cipher, pool, receiveQ, transmitQ}
	
    go func() {
        log.Println("Profiling server at http://localhost:6060/debug/pprof/")
        log.Fatal(http.ListenAndServe("0.0.0.0:6060", nil))
    }()

	go s.receive()
	go s.transmit()

	term := make(chan os.Signal, 1)

	signal.Notify(term, unix.SIGTERM)
	signal.Notify(term, os.Interrupt)

	select {
	case <-term:
	}

	fmt.Println("\nShutdown")
}
