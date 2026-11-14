package main

import (
	"encoding/binary"
	"log"
	"runtime"

	"github.com/nktauserum/catwire/common/models"
	"github.com/nktauserum/catwire/common/protocol"
	"github.com/nktauserum/catwire/server/routing"
)

func (s *server) receive() {
	for i := range runtime.NumCPU() {
		q := models.CreateQueue[uint32]()
		s.receiveQ = append(s.receiveQ, q)

		go func() {
			for {
				idx, ok := q.Receive()
				if !ok {
					break
				}

				buf := s.pool.Get(idx)

				header := protocol.Header{
					Flags:     binary.BigEndian.Uint32(buf.payload[0:4]),
					PeerIndex: binary.BigEndian.Uint32(buf.payload[4:8]),
					Counter:   binary.BigEndian.Uint64(buf.payload[8:16]),
					Nonce:     buf.payload[16:protocol.HeaderSize],
				}

				entry := s.table.Lookup(header.PeerIndex)
				if entry == nil {
					s.pool.Release(idx)
					continue
				}

				if header.Flags&protocol.F_HANDSHAKE != 0 {
					if buf.size != protocol.HeaderSize+protocol.HandshakeSize {
						s.pool.Release(idx)
						continue
					}

					idx, e := s.table.Find(buf.payload[protocol.HeaderSize:buf.size])
					if e {
						log.Printf("Couldn't find an available session for %v\n", buf.incomingAddr)
						s.pool.Release(idx)
						continue
					}

					entry = s.table.Lookup(idx)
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
					session.Active = true
					session.PublicAddr = buf.incomingAddr

					session.ReceiveKey, session.TransmitKey, e = s.cipher.GenerateServerKeys(buf.payload[protocol.HeaderSize:])
					if e {
						s.pool.Release(idx)
						continue
					}

					s.table.Store(idx, &session)

					var tx_buf [protocol.HeaderSize + protocol.HandshakeSize]byte

					binary.BigEndian.PutUint32(tx_buf[0:4], protocol.F_HANDSHAKE)
					binary.BigEndian.PutUint32(tx_buf[4:8], idx)
					binary.BigEndian.PutUint64(tx_buf[8:16], 0)

					copy(tx_buf[protocol.HeaderSize:], s.cipher.PublicKey[:])

					s.conn.WriteToUDP(tx_buf[:], buf.incomingAddr)

					log.Printf("Receive: Handshake from %v\n", buf.incomingAddr)
					s.pool.Release(idx)

				} else if header.Flags&protocol.F_DATA != 0 {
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
					decrypted, e := session.Decrypt(outBuf.payload[:], buf.payload[:buf.size])
					if e {
						s.pool.Release(idx)
						continue
					}

					addr := buf.incomingAddr

					entry.TransmitCounter.Add(1)
					s.pool.Release(idx)

					if nextIdx, in := routing.IsInternal(outBuf.payload[:decrypted]); in {
						outBuf.size = int(decrypted)
						s.transmitQ[nextIdx%uint32(len(s.transmitQ))].Send(outIdx)
						continue
					}
					s.tunnel.Write(outBuf.payload[:decrypted])
					s.pool.Release(outIdx)

					if session.PublicAddr != addr {
						if old := *entry.Session.Load(); old.PublicAddr != addr { // TODO: add replay check
							old.PublicAddr = addr
							s.table.Store(header.PeerIndex, &old)
						}
					}
				}
			}
		}()
	}

	var err error
	var hint uint32

	for {
		idx := s.pool.Acquire(hint)
		buf := s.pool.Get(idx)

		hint += 1

		buf.size, buf.incomingAddr, err = s.conn.ReadFromUDP(buf.payload[:])
		if err != nil {
			s.pool.Release(idx)
			continue
		}

		if buf.size <= protocol.HeaderSize {
			s.pool.Release(idx)
			continue
		}

		peerIndex := binary.BigEndian.Uint32(buf.payload[4:8])
		ok := s.receiveQ[peerIndex%uint32(len(s.receiveQ))].Send(idx)
		if !ok {
			break
		}
	}
}
