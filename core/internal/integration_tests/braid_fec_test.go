package integration_tests

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"io"
	mrand "math/rand"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apernet/hysteria/core/v2/client"
	"github.com/apernet/hysteria/core/v2/internal/integration_tests/mocks"
	"github.com/apernet/hysteria/core/v2/server"
	"github.com/apernet/quic-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type lossy1RTTPacketConn struct {
	net.PacketConn
	mu       sync.Mutex
	rng      *mrand.Rand
	lossRate float64
	dropped  atomic.Uint64
}

func newLossy1RTTPacketConn(inner net.PacketConn, lossRate float64, seed int64) *lossy1RTTPacketConn {
	return &lossy1RTTPacketConn{
		PacketConn: inner,
		rng:        mrand.New(mrand.NewSource(seed)),
		lossRate:   lossRate,
	}
}

func (c *lossy1RTTPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	// Drop only 1-RTT short-header packets (bit 7 == 0) so the TLS/QUIC handshake
	// completes deterministically while data traffic experiences real packet loss.
	if len(p) > 0 && p[0]&0x80 == 0 && c.lossRate > 0 {
		c.mu.Lock()
		drop := c.rng.Float64() < c.lossRate
		c.mu.Unlock()
		if drop {
			c.dropped.Add(1)
			return len(p), nil
		}
	}
	return c.PacketConn.WriteTo(p, addr)
}

type lossyConnFactory struct {
	lossRate float64
	seed     int64
}

func (f *lossyConnFactory) New(addr net.Addr) (net.PacketConn, error) {
	udpConn, err := net.ListenUDP("udp", nil)
	if err != nil {
		return nil, err
	}
	return newLossy1RTTPacketConn(udpConn, f.lossRate, f.seed), nil
}

func TestClientServerBraidFEC_LossyTCPAndUDP(t *testing.T) {
	tests := []struct {
		name                string
		disableChromeParrot bool
	}{
		{"ChromeParrotON", false},
		{"ChromeParrotOFF", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawSrvConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			require.NoError(t, err)
			srvConn := newLossy1RTTPacketConn(rawSrvConn, 0.15, 42)
			srvAddr := rawSrvConn.LocalAddr()

			auth := mocks.NewMockAuthenticator(t)
			auth.EXPECT().Authenticate(mock.Anything, mock.Anything, mock.Anything).Return(true, "braid-user")
			s, err := server.NewServer(&server.Config{
				TLSConfig:     serverTLSConfig(),
				Conn:          srvConn,
				Authenticator: auth,
				QUICConfig: server.QUICConfig{
					EnableFEC: true,
				},
				// Even if BandwidthConfig is set, negotiated Braid FEC must not stack Brutal.
				BandwidthConfig: server.BandwidthConfig{
					MaxTx: 10 * 1024 * 1024,
					MaxRx: 10 * 1024 * 1024,
				},
			})
			require.NoError(t, err)
			defer s.Close()
			go s.Serve()

			// TCP echo backend
			tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			tcpEcho := &tcpEchoServer{Listener: tcpLn}
			defer tcpEcho.Close()
			go tcpEcho.Serve()

			// UDP echo backend
			udpEchoConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			require.NoError(t, err)
			udpEcho := &udpEchoServer{Conn: udpEchoConn}
			defer udpEcho.Close()
			go udpEcho.Serve()

			c, info, err := client.NewClient(&client.Config{
				ConnFactory: &lossyConnFactory{lossRate: 0.15, seed: 84},
				ServerAddr:  srvAddr,
				TLSConfig:   client.TLSConfig{InsecureSkipVerify: true},
				QUICConfig: client.QUICConfig{
					DisableChromeParrot: tc.disableChromeParrot,
					EnableFEC:           true,
				},
				BandwidthConfig: client.BandwidthConfig{
					MaxTx: 10 * 1024 * 1024,
					MaxRx: 10 * 1024 * 1024,
				},
			})
			require.NoError(t, err)
			defer c.Close()

			require.True(t, info.FECEnabled, "FEC must be negotiated over 1-RTT /auth")
			require.True(t, info.UDPEnabled)
			require.Zero(t, info.Tx, "Brutal must not be stacked when Braid FEC is active")

			// 1. Bulk TCP echo (256 KB) across 15% loss in both directions.
			tcpConn, err := c.TCP(tcpLn.Addr().String())
			require.NoError(t, err)
			defer tcpConn.Close()

			tcpPayload := make([]byte, 256*1024)
			_, err = rand.Read(tcpPayload)
			require.NoError(t, err)

			readBuf := make([]byte, len(tcpPayload))
			readErrCh := make(chan error, 1)
			go func() {
				_, err := io.ReadFull(tcpConn, readBuf)
				readErrCh <- err
			}()
			_, err = tcpConn.Write(tcpPayload)
			require.NoError(t, err)
			require.NoError(t, <-readErrCh)
			require.Equal(t, tcpPayload, readBuf)

			// 2. UDP echo: 60 small datagrams + 5 fragmented 2200B datagrams (exercises fecPayloadHeadroom).
			hyUDP, err := c.UDP()
			require.NoError(t, err)
			defer hyUDP.Close()

			udpTarget := udpEchoConn.LocalAddr().String()
			const smallCount = 60
			const bigCount = 5
			totalSent := smallCount + bigCount
			msgs := make([][]byte, totalSent)
			expected := make(map[uint32][]byte, totalSent)
			for i := uint32(0); i < uint32(totalSent); i++ {
				sz := 120
				if i >= smallCount {
					sz = 2200
				}
				msg := make([]byte, sz)
				binary.BigEndian.PutUint32(msg[:4], i)
				_, _ = rand.Read(msg[4:])
				msgs[i] = msg
				expected[i] = msg
			}

			recvDone := make(chan int, 1)
			var recvCount atomic.Int32
			go func() {
				for {
					data, _, err := hyUDP.Receive()
					if err != nil {
						recvDone <- int(recvCount.Load())
						return
					}
					if len(data) >= 4 {
						id := binary.BigEndian.Uint32(data[:4])
						if want, ok := expected[id]; ok && assert.Equal(t, want, data) {
							if int(recvCount.Add(1)) == totalSent {
								recvDone <- totalSent
								return
							}
						}
					}
				}
			}()

			for _, msg := range msgs {
				require.NoError(t, hyUDP.Send(msg, udpTarget))
				time.Sleep(2 * time.Millisecond)
			}

			var received int
			select {
			case received = <-recvDone:
			case <-time.After(3 * time.Second):
				received = int(recvCount.Load())
			}
			// Without FEC, 15% loss in each direction gives ~72% round-trip UDP survival;
			// with Braid FEC it should be near 100%.
			require.GreaterOrEqual(t, received, totalSent-3, "expected FEC to recover almost all UDP datagrams under 15%% bidirectional loss (got %d/%d)", received, totalSent)

			statsProvider, ok := c.(interface{ QUICStats() quic.ConnectionStats })
			require.True(t, ok)
			stats := statsProvider.QUICStats()
			t.Logf("[%s] UDP=%d/%d | srvDropped=%d | repairsSent=%d repairsRecv=%d recovered=%d retxSaved=%d",
				tc.name, received, totalSent, srvConn.dropped.Load(),
				stats.FECRepairsSent, stats.FECRepairsReceived, stats.FECRecoveredPackets, stats.FECRetransmissionsSaved)
			require.Greater(t, stats.FECRepairsSent, uint64(0))
			require.Greater(t, stats.FECRepairsReceived, uint64(0))
			require.Greater(t, stats.FECRecoveredPackets, uint64(0))
		})
	}
}

func TestClientServerBraidFEC_BackwardCompatibility(t *testing.T) {
	tests := []struct {
		name      string
		serverFEC bool
		clientFEC bool
	}{
		{"ServerFEC_ClientStock", true, false},
		{"ServerStock_ClientFEC", false, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			require.NoError(t, err)
			auth := mocks.NewMockAuthenticator(t)
			auth.EXPECT().Authenticate(mock.Anything, mock.Anything, mock.Anything).Return(true, "compat-user")
			s, err := server.NewServer(&server.Config{
				TLSConfig:     serverTLSConfig(),
				Conn:          udpConn,
				Authenticator: auth,
				QUICConfig: server.QUICConfig{
					EnableFEC: tc.serverFEC,
				},
			})
			require.NoError(t, err)
			defer s.Close()
			go s.Serve()

			tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			tcpEcho := &tcpEchoServer{Listener: tcpLn}
			defer tcpEcho.Close()
			go tcpEcho.Serve()

			c, info, err := client.NewClient(&client.Config{
				ServerAddr: udpConn.LocalAddr(),
				TLSConfig:  client.TLSConfig{InsecureSkipVerify: true},
				QUICConfig: client.QUICConfig{
					EnableFEC: tc.clientFEC,
				},
			})
			require.NoError(t, err)
			defer c.Close()

			require.False(t, info.FECEnabled, "FEC must remain off when only one peer enables it")

			conn, err := c.TCP(tcpLn.Addr().String())
			require.NoError(t, err)
			defer conn.Close()

			msg := []byte("backward-compatible hysteria 2 traffic")
			_, err = conn.Write(msg)
			require.NoError(t, err)
			got := make([]byte, len(msg))
			_, err = io.ReadFull(conn, got)
			require.NoError(t, err)
			require.Equal(t, msg, got)

			stats := c.(interface{ QUICStats() quic.ConnectionStats }).QUICStats()
			require.Zero(t, stats.FECRepairsSent)
			require.Zero(t, stats.FECRepairsReceived)
		})
	}
}

func TestClientServerCongestionBraid(t *testing.T) {
	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)
	auth := mocks.NewMockAuthenticator(t)
	auth.EXPECT().Authenticate(mock.Anything, mock.Anything, mock.Anything).Return(true, "bbrv3-user")
	s, err := server.NewServer(&server.Config{
		TLSConfig:        serverTLSConfig(),
		Conn:             udpConn,
		Authenticator:    auth,
		CongestionConfig: server.CongestionConfig{Type: "braid"},
	})
	require.NoError(t, err)
	defer s.Close()
	go s.Serve()

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tcpEcho := &tcpEchoServer{Listener: tcpLn}
	defer tcpEcho.Close()
	go tcpEcho.Serve()

	c, info, err := client.NewClient(&client.Config{
		ServerAddr:       udpConn.LocalAddr(),
		TLSConfig:        client.TLSConfig{InsecureSkipVerify: true},
		CongestionConfig: client.CongestionConfig{Type: "braid"},
	})
	require.NoError(t, err)
	defer c.Close()
	require.False(t, info.FECEnabled)

	conn, err := c.TCP(tcpLn.Addr().String())
	require.NoError(t, err)
	defer conn.Close()

	msg := []byte("bbrv3 congestion control works cleanly")
	_, err = conn.Write(msg)
	require.NoError(t, err)
	got := make([]byte, len(msg))
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	require.Equal(t, msg, got)
}

type impaired1RTTPacketConn struct {
	net.PacketConn
	mu          sync.Mutex
	rng         *mrand.Rand
	lossRate    float64
	reorderRate float64
	maxJitter   time.Duration
	closed      atomic.Bool
	wg          sync.WaitGroup
	dropped     atomic.Uint64
	reordered   atomic.Uint64
}

func newImpaired1RTTPacketConn(inner net.PacketConn, lossRate, reorderRate float64, maxJitter time.Duration, seed int64) *impaired1RTTPacketConn {
	return &impaired1RTTPacketConn{
		PacketConn:  inner,
		rng:         mrand.New(mrand.NewSource(seed)),
		lossRate:    lossRate,
		reorderRate: reorderRate,
		maxJitter:   maxJitter,
	}
}

func (c *impaired1RTTPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	// Impair 1-RTT short-header packets (bit 7 == 0) with both random loss and out-of-order jitter.
	if len(p) > 0 && p[0]&0x80 == 0 {
		c.mu.Lock()
		drop := c.lossRate > 0 && c.rng.Float64() < c.lossRate
		var delay time.Duration
		if !drop && c.reorderRate > 0 && c.maxJitter > 0 && c.rng.Float64() < c.reorderRate {
			delay = time.Duration(c.rng.Int63n(int64(c.maxJitter)))
		}
		c.mu.Unlock()
		if drop {
			c.dropped.Add(1)
			return len(p), nil
		}
		if delay > 0 {
			cp := make([]byte, len(p))
			copy(cp, p)
			c.reordered.Add(1)
			c.wg.Add(1)
			time.AfterFunc(delay, func() {
				defer c.wg.Done()
				if !c.closed.Load() {
					_, _ = c.PacketConn.WriteTo(cp, addr)
				}
			})
			return len(p), nil
		}
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *impaired1RTTPacketConn) Close() error {
	c.closed.Store(true)
	err := c.PacketConn.Close()
	c.wg.Wait()
	return err
}

type impairedConnFactory struct {
	lossRate    float64
	reorderRate float64
	maxJitter   time.Duration
	seed        int64
}

func (f *impairedConnFactory) New(addr net.Addr) (net.PacketConn, error) {
	udpConn, err := net.ListenUDP("udp", nil)
	if err != nil {
		return nil, err
	}
	return newImpaired1RTTPacketConn(udpConn, f.lossRate, f.reorderRate, f.maxJitter, f.seed), nil
}

// TestClientServerBraidFEC_HighConcurrencyReorderAndChurn stresses Hysteria 2 + ChromeParrot +
// post-handshake ActivateFEC + FastOpen under simultaneous 20% bidirectional packet loss and 15%
// packet reordering across 24 concurrent TCP streams (including mid-flight stream aborts) and
// multi-session fragmented UDP relays (verifying zero duplicate datagrams and SHA-256 integrity).
func TestClientServerBraidFEC_HighConcurrencyReorderAndChurn(t *testing.T) {
	rawSrvConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)
	srvConn := newImpaired1RTTPacketConn(rawSrvConn, 0.20, 0.15, 12*time.Millisecond, 9001)
	srvAddr := rawSrvConn.LocalAddr()

	auth := mocks.NewMockAuthenticator(t)
	auth.EXPECT().Authenticate(mock.Anything, mock.Anything, mock.Anything).Return(true, "stress-user")
	s, err := server.NewServer(&server.Config{
		TLSConfig:     serverTLSConfig(),
		Conn:          srvConn,
		Authenticator: auth,
		QUICConfig: server.QUICConfig{
			EnableFEC: true,
		},
	})
	require.NoError(t, err)
	defer s.Close()
	go s.Serve()

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tcpEcho := &tcpEchoServer{Listener: tcpLn}
	defer tcpEcho.Close()
	go tcpEcho.Serve()

	udpEchoConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)
	udpEcho := &udpEchoServer{Conn: udpEchoConn}
	defer udpEcho.Close()
	go udpEcho.Serve()

	c, info, err := client.NewClient(&client.Config{
		ConnFactory: &impairedConnFactory{lossRate: 0.20, reorderRate: 0.15, maxJitter: 12 * time.Millisecond, seed: 9002},
		ServerAddr:  srvAddr,
		TLSConfig:   client.TLSConfig{InsecureSkipVerify: true},
		FastOpen:    true,
		QUICConfig: client.QUICConfig{
			EnableFEC: true, // ChromeParrot ON by default
		},
	})
	require.NoError(t, err)
	defer c.Close()
	require.True(t, info.FECEnabled)

	const (
		totalTCPStreams = 24
		abortEvery      = 4 // 6 aborted mid-flight, 18 completed with SHA-256 verification
		udpSessions     = 2
		udpPerSession   = 48
	)

	var wg sync.WaitGroup
	var tcpOK, tcpAborted atomic.Int32
	tcpErrCh := make(chan error, totalTCPStreams)

	for idx := 0; idx < totalTCPStreams; idx++ {
		wg.Add(1)
		go func(streamIdx int) {
			defer wg.Done()
			tc, err := c.TCP(tcpLn.Addr().String())
			if err != nil {
				tcpErrCh <- err
				return
			}
			defer tc.Close()

			payload := make([]byte, 32*1024+(streamIdx%4)*16*1024)
			_, _ = rand.Read(payload)
			if streamIdx%abortEvery == 3 {
				// Write partial data then close abruptly to stress QUIC stream reset / STOP_SENDING under FEC.
				_, _ = tc.Write(payload[:len(payload)/3])
				_ = tc.Close()
				tcpAborted.Add(1)
				return
			}

			wantSum := sha256.Sum256(payload)
			readDone := make(chan error, 1)
			gotBuf := make([]byte, len(payload))
			go func() {
				_, rerr := io.ReadFull(tc, gotBuf)
				readDone <- rerr
			}()
			if _, werr := tc.Write(payload); werr != nil {
				tcpErrCh <- werr
				return
			}
			if rerr := <-readDone; rerr != nil {
				tcpErrCh <- rerr
				return
			}
			if sha256.Sum256(gotBuf) != wantSum {
				tcpErrCh <- io.ErrUnexpectedEOF
				return
			}
			tcpOK.Add(1)
		}(idx)
	}

	var udpRecvTotal, udpDups atomic.Int32
	udpTarget := udpEchoConn.LocalAddr().String()
	for sIdx := 0; sIdx < udpSessions; sIdx++ {
		wg.Add(1)
		go func(sess int) {
			defer wg.Done()
			hyUDP, err := c.UDP()
			if err != nil {
				tcpErrCh <- err
				return
			}
			defer hyUDP.Close()

			expected := make(map[uint32][]byte, udpPerSession)
			msgs := make([][]byte, udpPerSession)
			for i := 0; i < udpPerSession; i++ {
				id := uint32(sess*1000 + i)
				sz := 160
				if i%6 == 0 {
					sz = 2600 // fragmented across multiple QUIC DATAGRAM frames with 24B FEC headroom
				}
				m := make([]byte, sz)
				binary.BigEndian.PutUint32(m[:4], id)
				_, _ = rand.Read(m[4:])
				expected[id] = m
				msgs[i] = m
			}

			doneRx := make(chan struct{})
			go func() {
				defer close(doneRx)
				seen := make(map[uint32]bool, udpPerSession)
				for {
					data, _, rerr := hyUDP.Receive()
					if rerr != nil {
						return
					}
					if len(data) < 4 {
						continue
					}
					id := binary.BigEndian.Uint32(data[:4])
					want, ok := expected[id]
					if !ok || !assert.Equal(t, want, data) {
						continue
					}
					if seen[id] {
						udpDups.Add(1)
						continue
					}
					seen[id] = true
					udpRecvTotal.Add(1)
					if len(seen) == udpPerSession {
						return
					}
				}
			}()

			for _, m := range msgs {
				if serr := hyUDP.Send(m, udpTarget); serr != nil {
					tcpErrCh <- serr
					return
				}
				time.Sleep(3 * time.Millisecond)
			}
			select {
			case <-doneRx:
			case <-time.After(4 * time.Second):
			}
		}(sIdx)
	}

	wg.Wait()
	close(tcpErrCh)
	for err := range tcpErrCh {
		require.NoError(t, err)
	}

	totalUDP := int32(udpSessions * udpPerSession)
	stats := c.(interface{ QUICStats() quic.ConnectionStats }).QUICStats()
	t.Logf("[HighConcurrency 20%%Loss+15%%Reorder] TCP ok=%d/18 aborted=%d/6 | UDP echo=%d/%d (dups=%d) | srvDropped=%d srvReordered=%d | FECRepairsSent=%d Recv=%d Recovered=%d Saved=%d",
		tcpOK.Load(), tcpAborted.Load(), udpRecvTotal.Load(), totalUDP, udpDups.Load(),
		srvConn.dropped.Load(), srvConn.reordered.Load(),
		stats.FECRepairsSent, stats.FECRepairsReceived, stats.FECRecoveredPackets, stats.FECRetransmissionsSaved)

	require.Equal(t, int32(18), tcpOK.Load())
	require.Equal(t, int32(6), tcpAborted.Load())
	require.Zero(t, udpDups.Load(), "Braid-FEC must never deliver duplicate UDP datagrams")
	// Without FEC, 20% loss each way yields ~64% round-trip survival (~61/96, even lower for 3-fragment 2600B packets ~26%!).
	require.GreaterOrEqual(t, udpRecvTotal.Load(), int32(82), "expected Braid-FEC to recover the vast majority of fragmented + small UDP packets under 20%% bi-dir loss")
	require.Greater(t, stats.FECRecoveredPackets, uint64(10))
}
