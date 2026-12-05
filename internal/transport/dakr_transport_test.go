package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/go-logr/logr"

	gen "github.com/devzero-inc/zxporter/gen/api/v1"
	"github.com/devzero-inc/zxporter/gen/api/v1/apiv1connect"
)

// requireHTTP2 answers 464 to anything but HTTP/2, as an AWS ALB does for a
// target group whose protocol version is HTTP2 or gRPC.
func requireHTTP2(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			w.WriteHeader(464)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// trusting returns a TLS config that trusts ts's certificate and sets nothing
// else, so ALPN is left to the transport under test.
func trusting(ts *httptest.Server) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	return &tls.Config{RootCAs: pool}
}

// exchangeVia runs the PAT exchange through a client built on the real dakr
// transport against ts, trusting ts's certificate.
func exchangeVia(t *testing.T, ts *httptest.Server) error {
	t.Helper()
	tr := newDakrTransport()
	tr.TLSClientConfig = trusting(ts)
	defer tr.CloseIdleConnections()

	c := NewDakrClient(ts.URL, "", logr.Discard()).(*RealDakrClient)
	c.clusterClient = apiv1connect.NewClusterServiceClient(&http.Client{Transport: tr}, ts.URL, connect.WithGRPC())
	_, err := c.ExchangePATForClusterToken(context.Background(), ClusterTokenExchangeRequest{
		PATToken: "dzu-x", ClusterName: "n", K8sProvider: "aws",
	})
	return err
}

func TestDakrTransportNegotiatesProtocol(t *testing.T) {
	cases := []struct {
		name      string
		serveH2   bool
		onlyH2    bool
		wantProto int
	}{
		// The ALB case: a front end that refuses HTTP/1.1.
		{name: "HTTP/2-only front end", serveH2: true, onlyH2: true, wantProto: 2},
		// A front end that offers both (hosted dakr's ingress) gets h2.
		{name: "front end offering h2 and HTTP/1.1", serveH2: true, wantProto: 2},
		// A front end that offers no h2 keeps working over HTTP/1.1.
		{name: "HTTP/1.1-only front end", serveH2: false, wantProto: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &exchangeServer{}
			var gotProto int
			mux := http.NewServeMux()
			path, h := apiv1connect.NewClusterServiceHandler(srv)
			mux.Handle(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotProto = r.ProtoMajor
				h.ServeHTTP(w, r)
			}))
			var handler http.Handler = mux
			if tc.onlyH2 {
				handler = requireHTTP2(mux)
			}
			ts := httptest.NewUnstartedServer(handler)
			ts.EnableHTTP2 = tc.serveH2
			ts.StartTLS()
			defer ts.Close()

			if err := exchangeVia(t, ts); err != nil {
				t.Fatalf("PAT exchange: %v", err)
			}
			if gotProto != tc.wantProto {
				t.Fatalf("request reached dakr over HTTP/%d, want HTTP/%d", gotProto, tc.wantProto)
			}
			if srv.got.GetClusterName() != "n" {
				t.Fatalf("dakr got %+v", srv.got)
			}
		})
	}
}

// Without HTTP/2 the exchange fails the way it did behind an ALB. Guards the
// test above against passing for a reason other than the transport.
func TestHTTP1OnlyClientGets464FromHTTP2OnlyFrontEnd(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewClusterServiceHandler(&exchangeServer{}))
	ts := httptest.NewUnstartedServer(requireHTTP2(mux))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	tr := newDakrTransport()
	tr.ForceAttemptHTTP2 = false
	tr.TLSClientConfig = trusting(ts)
	defer tr.CloseIdleConnections()
	client := apiv1connect.NewClusterServiceClient(&http.Client{Transport: tr}, ts.URL, connect.WithGRPC())
	_, err := client.CreateClusterToken(context.Background(), connect.NewRequest(&gen.CreateClusterTokenRequest{}))
	if err == nil || !strings.Contains(err.Error(), "464") {
		t.Fatalf("an HTTP/1.1-only client behind an HTTP/2-only front end got %v, want HTTP 464", err)
	}
}
