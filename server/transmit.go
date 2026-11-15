package main

import (
	"encoding/binary"
	"log"
	"runtime"

	"github.com/nktauserum/catwire/common/crypto"
	"github.com/nktauserum/catwire/common/protocol"
	"github.com/nktauserum/catwire/server/routing"
)

func (s *server) transmit() {
	for i := range runtime.NumCPU() {
		q := make(chan uint32, 1024) 
		s.transmitQ = append(s.transmitQ, q)

		go func() {
			for idx := range q {
				buf := s.pool.Get(idx)
				destIP := routing.ExtractDestinationIP(buf.payload[:buf.size])
				peerIndex, ok := routing.ExtractIndex(destIP)
				if !ok {
					s.pool.Release(idx)
					continue	
				}

				entry := s.table.Lookup(peerIndex)
				if entry == nil {
					s.pool.Release(idx)
					continue	
				}

				s_ptr := entry.Session.Load()
				if s_ptr == nil {
					s.pool.Release(idx)
					continue	
				}

				session := *s_ptr
				if !session.Active {
					s.pool.Release(idx)
					continue	
				}

				outIdx := s.pool.Acquire(uint32(i))
				outBuf := s.pool.Get(outIdx) 
				binary.BigEndian.PutUint32(outBuf.payload[0:4], protocol.F_DATA)
				binary.BigEndian.PutUint32(outBuf.payload[4:8], session.PeerIndex)
				binary.BigEndian.PutUint64(outBuf.payload[8:16], entry.TransmitCounter.Add(1)-1)
				crypto.RandomBytes(outBuf.payload[16:protocol.HeaderSize])

				encrypted, e := session.Encrypt(outBuf.payload[:], buf.payload[:buf.size])
				if e {
					log.Println("Error encrypt the packet")
					s.pool.Release(idx)
					s.pool.Release(outIdx)
					continue	
				}

				s.conn.WriteToUDP(outBuf.payload[:encrypted+uint64(protocol.HeaderSize)], session.PublicAddr)
				s.pool.Release(idx)
				s.pool.Release(outIdx)
			}
		}()
	}

	log.Printf("Transmit loop started: %v workers", runtime.NumCPU())

	var err error
	var hint uint32
	for {
		idx := s.pool.Acquire(hint)
		buf := s.pool.Get(idx)

		hint += 1

		buf.size, err = s.tunnel.Read(buf.payload[:])
		if err != nil {
			s.pool.Release(idx)
			continue
		}

		destIP := routing.ExtractDestinationIP(buf.payload[:buf.size])
		peerIndex, ok := routing.ExtractIndex(destIP)
		if !ok {
			return
		}

		s.transmitQ[peerIndex%uint32(len(s.transmitQ))] <- idx
	}
}
