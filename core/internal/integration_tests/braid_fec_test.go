package integration_tests

import (
	"crypto/rand"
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
					EnableFEC:     true,
					FECRedundancy: 0.35,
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
					FECRedundancy:       0.35,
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
	auth.EXPECT().Authenticate(mock.Anything, mock.Anything, mock.Anything).Return(true, "bbrv2-user")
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

	msg := []byte("bbrv2 congestion control works cleanly")
	_, err = conn.Write(msg)
	require.NoError(t, err)
	got := make([]byte, len(msg))
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	require.Equal(t, msg, got)
}
