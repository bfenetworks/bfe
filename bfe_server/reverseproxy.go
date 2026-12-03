// Copyright (c) 2019 The BFE Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Copyright 2011 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// HTTP reverse proxy handler

package bfe_server

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"

	"github.com/bfenetworks/go-lib/log"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	bfe_cluster_backend "github.com/bfenetworks/bfe/bfe_balance/backend"
	"github.com/bfenetworks/bfe/bfe_balance/bal_gslb"
	"github.com/bfenetworks/bfe/bfe_basic"
	"github.com/bfenetworks/bfe/bfe_basic/condition"
	"github.com/bfenetworks/bfe/bfe_config/bfe_cluster_conf/cluster_conf"
	"github.com/bfenetworks/bfe/bfe_config/bfe_conf"
	"github.com/bfenetworks/bfe/bfe_debug"
	"github.com/bfenetworks/bfe/bfe_fcgi"
	"github.com/bfenetworks/bfe/bfe_http"
	"github.com/bfenetworks/bfe/bfe_http2"
	modelprotocol "github.com/bfenetworks/bfe/bfe_model_protocol"
	"github.com/bfenetworks/bfe/bfe_module"
	"github.com/bfenetworks/bfe/bfe_modules/mod_body_process"
	"github.com/bfenetworks/bfe/bfe_route"
	"github.com/bfenetworks/bfe/bfe_route/bfe_cluster"
	"github.com/bfenetworks/bfe/bfe_spdy"
	"github.com/bfenetworks/bfe/bfe_util"
	"github.com/bfenetworks/bfe/bfe_util/epp"
	"github.com/bfenetworks/bfe/bfe_util/redis_client"
)

// TrailerPrefix is a magic prefix for ResponseWriter.Header map keys
// that, if present, signals that the map entry is actually for
// the response trailers, and not the response headers. The prefix
// is stripped after the ServeHTTP call finishes and the values are
// sent in the trailers.
//
// This mechanism is intended only for trailers that are not known
// prior to the headers being written. If the set of trailers is fixed
// or known before the header is written, the normal Go trailers mechanism
// is preferred:
//
//	https://golang.org/pkg/net/http/#ResponseWriter
//	https://golang.org/pkg/net/http/#example_ResponseWriter_trailers
const TrailerPrefix = "Trailer:"

// RoundTripperMap holds mappings from cluster-name to RoundTripper.
type RoundTripperMap map[string]bfe_http.RoundTripper

// ReverseProxy takes an incoming request and sends it to another server,
// proxying the response back to the client.
type ReverseProxy struct {
	// The transport used to perform proxy requests.
	// If no transport from clustername->transport map, create one.
	tsMu       sync.RWMutex
	transports RoundTripperMap
	bufferPool *bfe_util.FixedPool

	server     *BfeServer  // link to bfe server
	proxyState *ProxyState // state of proxy
}

// NewReverseProxy returns a new ReverseProxy.
func NewReverseProxy(server *BfeServer, state *ProxyState) *ReverseProxy {
	rp := new(ReverseProxy)
	rp.transports = make(RoundTripperMap)
	rp.server = server
	rp.proxyState = state
	rp.bufferPool = bfe_util.NewFixedPool(32 * 1024)
	return rp
}

// httpProtoSet set http proto for out request.
func httpProtoSet(outreq *bfe_http.Request) {
	outreq.Proto = "HTTP/1.1"
	outreq.ProtoMajor = 1
	outreq.ProtoMinor = 1
	outreq.Close = false
}

// hopByHopHeaderRemove remove hop-by-hop headers.
func hopByHopHeaderRemove(outreq, req *bfe_http.Request) {
	// Remove hop-by-hop headers to the backend.  Especially
	// important is "Connection" because we want a persistent
	// connection, regardless of what the client sent to us.  This
	// is modifying the same underlying map from req (shallow
	// copied above) so we only copy it if necessary.
	copiedHeaders := false
	for _, h := range bfe_basic.HopHeaders {
		hv := outreq.Header.Get(h)
		if hv == "" {
			continue
		}

		if h == "Te" && hv == "trailers" {
			// Issue 21096: tell backend applications that
			// care about trailer support that we support
			// trailers. (We do, but we don't go out of
			// our way to advertise that unless the
			// incoming client request thought it was
			// worth mentioning)
			continue
		}

		if !copiedHeaders {
			outreq.Header = make(bfe_http.Header, len(req.Header))
			bfe_http.CopyHeader(outreq.Header, req.Header)
			copiedHeaders = true
		}
		outreq.Header.Del(h)
	}
}

// setBackendAddr set backend addr to host of request url.
func setBackendAddr(req *bfe_http.Request, backend *bfe_cluster_backend.BfeBackend) {
	req.URL.Scheme = "http"
	req.URL.Host = backend.GetAddrInfo()
}

// compareHttpsConf compares two BackendHTTPS configurations and determines whether they are identical.
// Return:
// - bool: Returns true if all fields in src and dst are identical, otherwise false.
func compareHttpsConf(src, dst *cluster_conf.BackendHTTPS) bool {
	// Check if either src or dst is nil
	if src == nil || dst == nil {
		return src == dst // Both must be nil to be equal
	}

	// Compare RSHost
	if (src.RSHost == nil) != (dst.RSHost == nil) || (src.RSHost != nil && *src.RSHost != *dst.RSHost) {
		return false
	}

	// Compare RSInsecureSkipVerify
	if (src.RSInsecureSkipVerify == nil) != (dst.RSInsecureSkipVerify == nil) || (src.RSInsecureSkipVerify != nil && *src.RSInsecureSkipVerify != *dst.RSInsecureSkipVerify) {
		return false
	}

	// Compare RSCAList
	if (src.RSCAList == nil) != (dst.RSCAList == nil) {
		return false
	}
	if src.RSCAList != nil && dst.RSCAList != nil {
		if len(*src.RSCAList) != len(*dst.RSCAList) {
			return false
		}
		for i := range *src.RSCAList {
			if (*src.RSCAList)[i] != (*dst.RSCAList)[i] {
				return false
			}
		}
	}

	// Compare BFECertFile
	if (src.BFECertFile == nil) != (dst.BFECertFile == nil) || (src.BFECertFile != nil && *src.BFECertFile != *dst.BFECertFile) {
		return false
	}

	// Compare BFEKeyFile
	if (src.BFEKeyFile == nil) != (dst.BFEKeyFile == nil) || (src.BFEKeyFile != nil && *src.BFEKeyFile != *dst.BFEKeyFile) {
		return false
	}

	return true
}

func (p *ReverseProxy) setTransports(clusterMap bfe_route.ClusterMap) {
	p.tsMu.Lock()
	defer p.tsMu.Unlock()

	newTransports := make(RoundTripperMap)
	for cluster, conf := range clusterMap {
		transport, ok := p.transports[cluster]
		if !ok {
			transport = createTransport(conf)
			newTransports[cluster] = transport
			continue
		}

		switch t := transport.(type) {
		case *bfe_http.Transport:
			// get transport, check if transport needs update
			backendConf := conf.BackendConf()

			proto := "http"
			if t.HttpsConf != nil {
				proto = "https"
			}

			if (proto != *backendConf.Protocol) ||
				!compareHttpsConf(t.HttpsConf, conf.BackendHTTPSConf()) ||
				(t.MaxIdleConnsPerHost != *backendConf.MaxIdleConnsPerHost) ||
				(t.MaxConnsPerHost != *backendConf.MaxConnsPerHost) ||
				(t.ResponseHeaderTimeout != time.Millisecond*time.Duration(*backendConf.TimeoutResponseHeader)) ||
				(t.ReqWriteBufferSize != conf.ReqWriteBufferSize()) ||
				(t.ReqFlushInterval != conf.ReqFlushInterval()) {
				// create new transport with newConf instead of update transport
				// update transport needs lock
				transport = createTransport(conf)
				newTransports[cluster] = transport
				continue
			}
			newTransports[cluster] = transport
		default:
			transport = createTransport(conf)
			newTransports[cluster] = transport
		}
	}

	p.transports = newTransports
}

// getTransport return transport from map, if not exist, create a transport.
func (p *ReverseProxy) getTransport(cluster *bfe_cluster.BfeCluster) bfe_http.RoundTripper {
	p.tsMu.RLock()
	transport, ok := p.transports[cluster.Name]
	p.tsMu.RUnlock()

	if !ok {
		transport = createTransport(cluster)
		p.tsMu.Lock()
		p.transports[cluster.Name] = transport
		p.tsMu.Unlock()
	}

	return transport
}

func createTransport(cluster *bfe_cluster.BfeCluster) bfe_http.RoundTripper {
	backendConf := cluster.BackendConf()
	protocol := *backendConf.Protocol

	log.Logger.Debug("create a new transport for %s, timeout %d", cluster.Name, *backendConf.TimeoutResponseHeader)

	switch protocol {
	case "http", "https":
		// cluster has its own Connect Server Timeout.
		// so each cluster has a different transport
		// once cluster's timeout updated, dailer use new value
		dailer := func(network, add string) (net.Conn, error) {
			timeout := time.Duration(cluster.TimeoutConnSrv()) * time.Millisecond
			return net.DialTimeout(network, add, timeout)
		}

		transport := &bfe_http.Transport{
			Dial:                  dailer,
			DisableKeepAlives:     (*backendConf.MaxIdleConnsPerHost) == 0,
			MaxIdleConnsPerHost:   *backendConf.MaxIdleConnsPerHost,
			ResponseHeaderTimeout: time.Millisecond * time.Duration(*backendConf.TimeoutResponseHeader),
			ReqWriteBufferSize:    cluster.ReqWriteBufferSize(),
			ReqFlushInterval:      cluster.ReqFlushInterval(),
			DisableCompression:    true,
			MaxConnsPerHost:       *backendConf.MaxConnsPerHost,
		}
		if protocol == "https" {
			transport.SetHttpsConf(cluster.BackendHTTPSConf())
		}
		return transport
	case "fcgi":
		return &bfe_fcgi.Transport{
			Root:    backendConf.FCGIConf.Root,
			EnvVars: backendConf.FCGIConf.EnvVars,
		}
	case "h2c":
		return &bfe_http2.Transport{
			T: &http2.Transport{
				AllowHTTP: true,
				DialTLS: func(network, addr string, cfg *tls.Config) (net.Conn, error) {
					timeout := time.Duration(cluster.TimeoutConnSrv()) * time.Millisecond
					return net.DialTimeout(network, addr, timeout)
				},
			},
		}
	default:
		/* never come here */
		log.Logger.Warn("unknown cluster protocol %s", protocol)
		return nil
	}
}

// clusterInvoke invoke cluster to get response.
func (p *ReverseProxy) clusterInvoke(srv *BfeServer, cluster *bfe_cluster.BfeCluster,
	request *bfe_basic.Request, rw bfe_http.ResponseWriter) (
	res *bfe_http.Response, action int, err error) {
	var clusterBackend *bfe_cluster_backend.BfeBackend
	var bal *bal_gslb.BalanceGslb
	var outreq *bfe_http.Request = request.OutRequest

	// mark start/end of cluster invoke
	request.Stat.ClusterStart = time.Now()
	defer func() {
		request.Stat.ClusterEnd = time.Now()
	}()

	clusterTransport := p.getTransport(cluster)

	// look up for balance
	bal, err = srv.balTable.Lookup(cluster.Name)
	if err != nil {
		log.Logger.Warn("no balance for %s", cluster.Name)
		request.Stat.ResponseStart = time.Now()
		request.ErrCode = bfe_basic.ErrBkNoCluster
		request.ErrMsg = err.Error()
		p.proxyState.ErrBkNoBalance.Inc(1)
		action = closeAfterReply
		return
	}

	// When request.RetryTime exceeds some value, srv.clusterTable.Lookup()
	// will return error. Here set a limit of 20, to avoid endless loop
	for i := 0; i < 20; i++ {
		clusterBackend = nil
		err = nil
		if bal.BalanceMode == cluster_conf.BalanceModeEPP {
			eppClient := request.GetContext(bal_gslb.REQ_CTX_EPP)
			if eppClient != nil {
				eppClient.(*epp.EppClient).Close()
				request.SetContext(bal_gslb.REQ_CTX_EPP, nil)
			}
			clusterBackend, err = bal.BalanceEpp(request)
			if bal_gslb.IsEPPRejected(err) {
				// EPP refused admission (flow control): a decision, not a
				// failure. Never fall back to local balancing, which would
				// push the request into the saturated pool anyway (issue #1482).
				break
			}
		}
		if clusterBackend == nil {
			// get backend with cluster-name and request
			clusterBackend, err = bal.Balance(request)
			if err == bfe_basic.ErrBkCrossRetryBalance {
				request.RetryTime += 1
				continue
			}
		}

		if err != nil {
			// p.proxystate counter is set by bal.Balance(), only log
			log.Logger.Warn("cluster [%s] select backend failed, err[%s]", cluster.Name,
				err.Error())
			break
		}

		// err == nil if and only if we choose a new backend,
		// decr old backend connection num
		if request.Trans.Backend != nil {
			request.Trans.Backend.DecConnNum()
			request.Trans.Backend = nil
		}
		request.SetRequestTransport(clusterBackend, clusterTransport)

		log.Logger.Debug("ReverseProxy.Invoke(): before HandleForward backend %s:%d",
			request.Trans.Backend.Addr, request.Trans.Backend.Port)

		// Callback for HandleForward
		hl := srv.CallBacks.GetHandlerList(bfe_module.HandleForward)
		if hl != nil {
			retVal := hl.FilterForward(request)
			switch retVal {
			case bfe_module.BfeHandlerFinish:
				// close the connection after response
				action = closeAfterReply
				return
			}
		}

		log.Logger.Debug("ReverseProxy.Invoke(): after HandleForward backend %s:%d",
			request.Trans.Backend.Addr, request.Trans.Backend.Port)

		// set backend addr to out request
		backend := request.Trans.Backend
		backend.IncConnNum()
		setBackendAddr(outreq, backend)

		// invoke backend
		request.Stat.BackendStart = time.Now()
		if i == 0 {
			// record start time of the first try
			request.Stat.BackendFirst = request.Stat.BackendStart
		}

		transport := request.Trans.Transport

		res, err = transport.RoundTrip(outreq)

		request.Stat.BackendEnd = time.Now()

		// record backend info to request, no matter succeed or fail
		request.Backend.SubclusterName = backend.SubCluster
		request.Backend.BackendName = backend.Name
		request.Backend.BackendAddr = backend.Addr
		request.Backend.BackendPort = uint32(backend.Port)

		if err == nil {
			if checkBackendStatus(cluster.OutlierDetectionHttpCode(), res.StatusCode) {
				backend.OnFailByCluster(cluster)
			} else {
				backend.OnSuccess()
			}

			// clear err msg in req.
			// this step is required, if finally succeed after retry
			request.ErrCode = nil
			request.ErrMsg = ""

			// record body size of request after forward
			// BodySize is published by the transport writeLoop goroutine
			// (bfe_http/request.go), which may still be running here: load it
			// atomically to keep -race clean.
			request.Stat.BodyLenIn = int(atomic.LoadUint32(&outreq.State.BodySize))

			if bfe_debug.DebugServHTTP {
				log.Logger.Debug("ReverseProxy.ServeHTTP(): get response from %s", backend.Name)
			}
			break
		}

		// fail in invoking backend
		log.Logger.Info("[%s] [%s:%d] roundtrip %s", cluster.Name, backend.Addr, backend.Port, err)
		p.proxyState.ErrBkRequestBackend.Inc(1)

		// deal with errors here, possible error type:
		//  1. connect backend error
		//  2. read client request body error(POST/PUT)
		//  3. write backend error
		//     a. haven't write any byte
		//     b. already write part of data
		//  4. read backend error
		//  5. other error
		allowRetry := false
		switch err.(type) {
		case bfe_http.ConnectError, bfe_fcgi.ConnectError:
			// if error happens in dial phrase, we can retry
			request.ErrCode = bfe_basic.ErrBkConnectBackend
			request.ErrMsg = err.Error()
			p.proxyState.ErrBkConnectBackend.Inc(1)
			allowRetry = true
			backend.OnFailByCluster(cluster)

		case bfe_http.WriteRequestError, bfe_fcgi.WriteRequestError:
			var be *mod_body_process.BPError
			if errors.As(err, &be) {
				// body process error, no retry
				request.ErrCode = bfe_basic.ErrBkBodyProcess
				request.ErrMsg = err.Error()
				p.proxyState.ErrBkBodyProcess.Inc(1)
				allowRetry = false
				action = closeAfterReply
				break
			}

			request.ErrCode = bfe_basic.ErrBkWriteRequest
			request.ErrMsg = err.Error()
			p.proxyState.ErrBkWriteRequest.Inc(1)
			allowRetry = checkAllowRetry(cluster.RetryLevel(), outreq)

			// if error is caused by backend server
			rerr := err.(bfe_http.WriteRequestError)
			if !rerr.CheckTargetError(request.RemoteAddr) {
				backend.OnFailByCluster(cluster)
			}

		case bfe_http.ReadRespHeaderError, bfe_fcgi.ReadRespHeaderError:
			request.ErrCode = bfe_basic.ErrBkReadRespHeader
			request.ErrMsg = err.Error()
			p.proxyState.ErrBkReadRespHeader.Inc(1)
			allowRetry = checkAllowRetry(cluster.RetryLevel(), outreq)
			backend.OnFailByCluster(cluster)

		case bfe_http.RespHeaderTimeoutError:
			request.ErrCode = bfe_basic.ErrBkRespHeaderTimeout
			request.ErrMsg = err.Error()
			p.proxyState.ErrBkRespHeaderTimeout.Inc(1)
			allowRetry = checkAllowRetry(cluster.RetryLevel(), outreq)
			backend.OnFailByCluster(cluster)

		case bfe_http.TransportBrokenError:
			request.ErrCode = bfe_basic.ErrBkTransportBroken
			request.ErrMsg = err.Error()
			p.proxyState.ErrBkTransportBroken.Inc(1)
			allowRetry = checkAllowRetry(cluster.RetryLevel(), outreq)

		default:
			// never go here
			log.Logger.Info("roundtrip %s %s", reflect.TypeOf(err), err)
		}

		if !allowRetry {
			log.Logger.Debug("request fail, not retry now")
			p.proxyState.ClientReqFailWithNoRetry.Inc(1)
			break
		}

		request.RetryTime += 1
	}

	// have retry?
	if request.RetryTime > 0 {
		p.proxyState.ClientReqWithRetry.Inc(1)
	}
	// have cross-cluster retry?
	if request.Stat.IsCrossCluster {
		p.proxyState.ClientReqWithCrossRetry.Inc(1)
	}

	log.Logger.Debug("clusterInvoke %v %v", res, err)
	return
}

// sendResponse send http response to client.
func (p *ReverseProxy) sendResponse(rw bfe_http.ResponseWriter, res *bfe_http.Response,
	flushInterval time.Duration, cancelOnClientClose bool) error {
	// prepare SignCalculator for response
	p.prepareSigner(rw, res)

	bfe_http.CopyHeader(rw.Header(), res.Header)

	// note: writeheader don't guarantee send header
	rw.WriteHeader(res.StatusCode)

	err := p.copyResponse(rw, res.Body, flushInterval, cancelOnClientClose)
	res.Body.Close() // close now, instead of defer, to populate res.Trailer
	if err != nil {
		return err
	}

	if res.H2Trailer == nil {
		return nil
	}

	if len(*res.H2Trailer) > 0 {
		// Force chunking if we saw a response trailer.
		// This prevents net/http from calculating the length for short
		// bodies and adding a Content-Length.
		if fl, ok := rw.(bfe_http.Flusher); ok {
			fl.Flush()
		}
	}

	for k, vv := range *res.H2Trailer {
		k = TrailerPrefix + k
		for _, v := range vv {
			rw.Header().Add(k, v)
		}
	}
	return nil
}

// prepareSigner prepare SignCalculator for response.
func (p *ReverseProxy) prepareSigner(rw bfe_http.ResponseWriter, res *bfe_http.Response) {
	// not need to add signature for respsone
	if res.Signer == nil {
		return
	}

	// prepare Singer for signature
	if resp, ok := rw.(*response); ok {
		resp.SetSigner(res.Signer)
	}
}

// FinishReq should be invoked after quit ServHTTP().
func (p *ReverseProxy) FinishReq(rw bfe_http.ResponseWriter, request *bfe_basic.Request) (action int) {
	// get instance of BfeServer
	srv := p.server

	// desc connection num after request finish
	defer func() {
		// desc backend connection counter
		if request.Trans.Backend != nil {
			request.Trans.Backend.DecConnNum()
		}
	}()

	// Callback for HandleRequestFinish
	hl := srv.CallBacks.GetHandlerList(bfe_module.HandleRequestFinish)
	if hl != nil {
		retVal := hl.FilterResponse(request, request.HttpResponse)
		switch retVal {
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			return
		}
	}

	return
}

func (p *ReverseProxy) setTimeout(stage bfe_basic.OperationStage,
	conn net.Conn, req *bfe_http.Request, d time.Duration) {
	switch b := req.Body.(type) {
	case *bfe_http2.RequestBody: // http2
		if d >= 0 {
			if stage == bfe_basic.StageReadReqBody {
				bfe_http2.SetReadStreamTimeout(b, d)
			}
			if stage == bfe_basic.StageWriteClient {
				bfe_http2.SetWriteStreamTimeout(b, d)
			}
			if stage == bfe_basic.StageEndRequest {
				bfe_http2.SetConnTimeout(b, d)
			}
		} else {
			//skip timeout setingg
		}
	case *bfe_spdy.RequestBody: // spdy
		if stage == bfe_basic.StageReadReqBody {
			bfe_spdy.SetReadStreamTimeout(b, d)
		}
		if stage == bfe_basic.StageWriteClient {
			bfe_spdy.SetWriteStreamTimeout(b, d)
		}
		if stage == bfe_basic.StageEndRequest {
			bfe_spdy.SetConnTimeout(b, d)
		}
	default: // http
		timeout := time.Time{} //no timeout
		if d >= 0 {
			timeout = time.Now().Add(d)
		} else {
			//skip timeout setingg
		}

		if stage == bfe_basic.StageReadReqBody || stage == bfe_basic.StageEndRequest {
			conn.SetReadDeadline(timeout)
		}
		if stage == bfe_basic.StageWriteClient {
			conn.SetWriteDeadline(timeout)
		}
	}
}

func (p *ReverseProxy) setReadClientAgainTimeout(cluster *bfe_cluster.BfeCluster, conn net.Conn) {
	// for idle time + read next header time
	conn.SetReadDeadline(time.Now().Add(cluster.TimeoutReadClientAgain()))
}

// ServeHTTP processes http request and send http response.
//
// Params:
//   - rw : context for sending response
//   - request: context for request
//
// Return:
//   - action: action to do after ServeHTTP
func (p *ReverseProxy) ServeHTTP(rw bfe_http.ResponseWriter, basicReq *bfe_basic.Request) (action int) {
	var err error
	var res *bfe_http.Response
	var hl *bfe_module.HandlerList
	var retVal int
	var clusterName string
	var cluster *bfe_cluster.BfeCluster
	var outreq *bfe_http.Request
	var serverConf *bfe_route.ServerDataConf
	var writeTimer *time.Timer
	var ok bool
	var eppClient *epp.EppClient

	req := basicReq.HttpRequest
	isRedirect := false
	resFlushInterval := time.Duration(0)
	cancelOnClientClose := false

	timeoutReadClient := time.Duration(cluster_conf.DefaultReadClientTimeout) * time.Millisecond
	timeoutWriteClient := time.Duration(cluster_conf.DefaultWriteClientTimeout) * time.Millisecond
	timeoutReadClientAgain := time.Duration(cluster_conf.DefaultReadClientAgainTimeout) * time.Millisecond

	// get instance of BfeServer
	srv := p.server

	// set clientip of original user for request
	setClientAddr(basicReq)

	// Callback for HandleBeforeLocation
	hl = srv.CallBacks.GetHandlerList(bfe_module.HandleBeforeLocation)
	if hl != nil {
		retVal, res = hl.FilterRequest(basicReq)
		basicReq.HttpResponse = res
		switch retVal {
		case bfe_module.BfeHandlerClose:
			// close the connection directly (with no response)
			action = closeDirectly
			return
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			goto send_response
		case bfe_module.BfeHandlerRedirect:
			// make redirect
			Redirect(rw, req, basicReq.Redirect.Url, basicReq.Redirect.Code, basicReq.Redirect.Header)
			isRedirect = true
			basicReq.BfeStatusCode = basicReq.Redirect.Code
			goto send_response
		case bfe_module.BfeHandlerResponse:
			goto response_got
		}
	}

	// find product
	if err := srv.findProduct(basicReq); err != nil {
		basicReq.ErrCode = bfe_basic.ErrBkFindProduct
		basicReq.ErrMsg = err.Error()
		p.proxyState.ErrBkFindProduct.Inc(1)
		log.Logger.Info("FindProduct error[%s] host[%s] vip[%s] clientip[%s]", err.Error(),
			basicReq.HttpRequest.Host, basicReq.Session.Vip, basicReq.ClientAddr)

		// close connection
		res = bfe_basic.CreateInternalSrvErrResp(basicReq)
		action = closeAfterReply
		goto response_got
	}

	// Callback for HandleFoundProduct
	hl = srv.CallBacks.GetHandlerList(bfe_module.HandleFoundProduct)
	if hl != nil {
		retVal, res = hl.FilterRequest(basicReq)
		basicReq.HttpResponse = res
		switch retVal {
		case bfe_module.BfeHandlerClose:
			// close the connection directly (with no response)
			action = closeDirectly
			return
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			goto send_response
		case bfe_module.BfeHandlerRedirect:
			// make redirect
			Redirect(rw, req, basicReq.Redirect.Url, basicReq.Redirect.Code, basicReq.Redirect.Header)
			isRedirect = true
			basicReq.BfeStatusCode = basicReq.Redirect.Code
			goto send_response
		case bfe_module.BfeHandlerResponse:
			goto response_got
		}
	}

	// find cluster
	if err = srv.findCluster(basicReq); err != nil {
		basicReq.ErrCode = bfe_basic.ErrBkFindLocation
		basicReq.ErrMsg = err.Error()
		p.proxyState.ErrBkFindLocation.Inc(1)
		log.Logger.Info("FindLocation error[%s] host[%s]", err, basicReq.HttpRequest.Host)

		// close connection
		res = bfe_basic.CreateInternalSrvErrResp(basicReq)
		action = closeAfterReply
		goto response_got
	}
	clusterName = basicReq.Route.ClusterName

	// look up for cluster
	serverConf = basicReq.SvrDataConf.(*bfe_route.ServerDataConf)
	cluster, err = serverConf.ClusterTable.Lookup(clusterName)
	if err != nil {
		log.Logger.Warn("no cluster for %s", clusterName)
		basicReq.Stat.ResponseStart = time.Now()
		basicReq.ErrCode = bfe_basic.ErrBkNoCluster
		basicReq.ErrMsg = err.Error()
		p.proxyState.ErrBkNoCluster.Inc(1)

		res = bfe_basic.CreateInternalSrvErrResp(basicReq)
		action = closeAfterReply
		goto response_got
	}

	basicReq.Backend.ClusterName = clusterName

	// set deadline to finish read client request body
	timeoutReadClient = cluster.TimeoutReadClient()
	resFlushInterval = cluster.ResFlushInterval()
	cancelOnClientClose = cluster.CancelOnClientClose()
	timeoutWriteClient = cluster.TimeoutWriteClient()
	timeoutReadClientAgain = cluster.TimeoutReadClientAgain()

	if basicReq.IsSse {
		timeoutReadClient = -1
		timeoutWriteClient = -1
		cancelOnClientClose = true
	}

	p.setTimeout(bfe_basic.StageReadReqBody, basicReq.Connection, req, timeoutReadClient)

	// Callback for HandleAfterLocation
	hl = srv.CallBacks.GetHandlerList(bfe_module.HandleAfterLocation)
	if hl != nil {
		retVal, res = hl.FilterRequest(basicReq)
		basicReq.HttpResponse = res
		switch retVal {
		case bfe_module.BfeHandlerClose:
			// close the connection directly (with no response)
			action = closeDirectly
			return
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			goto send_response
		case bfe_module.BfeHandlerRedirect:
			// make redirect
			Redirect(rw, req, basicReq.Redirect.Url, basicReq.Redirect.Code, basicReq.Redirect.Header)

			isRedirect = true

			basicReq.BfeStatusCode = basicReq.Redirect.Code
			goto send_response
		case bfe_module.BfeHandlerResponse:
			goto response_got
		}
	}

	if bfe_debug.DebugServHTTP {
		log.Logger.Debug("ReverseProxy.ServeHTTP(): cluster name = %s", clusterName)
	}

	// prepare out request to downstream RS backend
	outreq = new(bfe_http.Request)
	*outreq = *req // includes shallow copies of maps, but okay
	basicReq.OutRequest = outreq

	// set http proto for out request
	httpProtoSet(outreq)
	// remove hop-by-hop headers
	hopByHopHeaderRemove(outreq, req)

	if cluster.DisableHostHeader {
		// if cluster.DisableHostHeader is true, del outreq.Host
		outreq.Host = ""
	}

	/*
		// do body process before forwarding
		bf, ok = outreq.Body.(BufferFiller)
		if ok {
			// if body is BufferFiller, call FillBuffer to process body before forwarding
			for err == nil {
				err = bf.FillBuffer()
			}
			if err != io.EOF {
				basicReq.ErrCode = bfe_basic.ErrBkBodyProcess
				basicReq.ErrMsg = err.Error()

				p.proxyState.ErrBkBodyProcess.Inc(1)

				// close connection
				res = bfe_basic.CreateSpecifiedContentResp(basicReq, bfe_http.StatusBadRequest, "text/plain",
					fmt.Sprintf("Error %s: %s", basicReq.ErrCode.Error(), basicReq.ErrMsg))
				action = closeAfterReply
				goto send_response
			}
		}
	*/
	// invoke cluster to get response
	res, action, err = p.clusterInvoke(srv, cluster, basicReq, rw)
	basicReq.HttpResponse = res

	// Note: The runtime will not GC the objects referenced by basicReq.SvrDataConf until the request
	// has been processed. But the request may last a long time. It's better to remove the reference
	// to objects which are not used any more.
	basicReq.SvrDataConf = nil

	if err != nil || res == nil {
		eppclient := basicReq.GetContext(bal_gslb.REQ_CTX_EPP)
		if eppclient != nil {
			eppclient.(*epp.EppClient).Close()
			basicReq.SetContext(bal_gslb.REQ_CTX_EPP, nil)
		}

		basicReq.Stat.ResponseStart = time.Now()
		basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
		res = bfe_basic.CreateInternalSrvErrResp(basicReq)
		goto response_got
	}
	if resFlushInterval == 0 && basicReq.HttpRequest.Header.Get("Accept") == "text/event-stream" {
		resFlushInterval = cluster.DefaultSSEFlushInterval()
	}

response_got:
	// Invariant guard: for any response about to be sent, HttpResponse must
	// be attached. Internal response construction paths (e.g. an early
	// version of CreateSpecifiedContentResp) once omitted the assignment,
	// causing a nil pointer panic in HandleReadResponse/HandleRequestFinish
	// callbacks (bfenetworks/bfe#1359).
	if res != nil && basicReq.HttpResponse == nil {
		basicReq.HttpResponse = res
	}
	if res != nil && res.IsSse {
		if !basicReq.IsSse {
			timeoutReadClient = -1
			p.setTimeout(bfe_basic.StageReadReqBody, basicReq.Connection, req, timeoutReadClient)

			timeoutWriteClient = -1
			cancelOnClientClose = true
			basicReq.IsSse = true
		}
	}

	eppClient, ok = basicReq.GetContext(bal_gslb.REQ_CTX_EPP).(*epp.EppClient)
	if ok {
		basicReq.SetContext(bal_gslb.REQ_CTX_EPP, nil)
		eppClient.ProcRespHeader(res.Header, false)
		b := epp.NewEppResponseBodyFilter(res.Body, eppClient)
		res.Body = b
	}

	// timeout for write response to client
	// Note: we use io.Copy() to read from backend and write to client.
	// For avoid from blocking on client conn or backend conn forever,
	// we must timeout both conns after specified duration.
	p.setTimeout(bfe_basic.StageWriteClient, basicReq.Connection, req, timeoutWriteClient)
	writeTimer = time.AfterFunc(timeoutWriteClient, func() {
		if basicReq.Trans.Transport != nil {
			// TODO: process bfe_fcgi.Transport & bfe_http2.Transport
			switch t := basicReq.Trans.Transport.(type) {
			case *bfe_http.Transport:
				t.CancelRequest(req)
			default:
				// do nothing
			}
		}

	})
	defer writeTimer.Stop()

	// for read next request
	defer p.setTimeout(bfe_basic.StageEndRequest, basicReq.Connection, req, timeoutReadClientAgain)

	defer res.Body.Close()

	// Callback for HandleReadResponse
	hl = srv.CallBacks.GetHandlerList(bfe_module.HandleReadResponse)
	if hl != nil {
		retVal = hl.FilterResponse(basicReq, res)
		switch retVal {
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			goto send_response
		case bfe_module.BfeHandlerRedirect:
			// make redirect
			Redirect(rw, req, basicReq.Redirect.Url, basicReq.Redirect.Code, basicReq.Redirect.Header)
			isRedirect = true
			basicReq.BfeStatusCode = basicReq.Redirect.Code
			goto send_response
		}
	}

send_response:
	// send http response to client
	basicReq.Stat.ResponseStart = time.Now()

	if !isRedirect && res != nil {
		err = p.sendResponse(rw, res, resFlushInterval, cancelOnClientClose)
		if err != nil {
			// Note: for h2/spdy protocol, not close client conn when send
			// response error. h2/spdy module will close conn/stream properly
			if !CheckSupportMultiplex(basicReq.Session.Proto) {
				action = closeAfterReply
			}
			basicReq.ErrCode = bfe_basic.ErrClientWrite
			basicReq.ErrMsg = err.Error()

			p.proxyState.ErrClientWrite.Inc(1)
		}
	}
	return
}

func (p *ReverseProxy) copyResponse(dst io.Writer, src io.ReadCloser,
	flushInterval time.Duration, cancelOnClientClose bool) error {

	// Note: When server is blocking on read from backend (eg. io.Copy(dst, src)),
	// if the client has disconnected, cancel the block operation immediately.
	//
	// Note: cancelOnClientClose feature must be enabled for AVS client (over http2)
	//
	// Note: clientClosed is also the attribution guard for copy errors
	// (issue #1474): when the watcher fired, a subsequent src read error is
	// a client-abort consequence, not an upstream drop.
	var clientClosed int32
	if cancelOnClientClose {
		if cn, ok := dst.(bfe_http.CloseNotifier); ok {
			cw := bfe_http.NewCloseWatcher(cn, func() {
				atomic.StoreInt32(&clientClosed, 1)
				// Note: src is type of bfe_http.bodyEofSignal. Close() on src will
				// close the underlying connection if response not ready.
				// Duplicated Close() will be ignore.
				src.Close()
			})
			go cw.WatchLoop()
			defer cw.Stop()
		}
	}

	// Track write-side errors so a copy failure can be attributed to the
	// failing side instead of labeling everything a client write error
	// (issue #1474).
	var writeErr error
	tracked := &writeErrorTracker{w: dst, err: &writeErr}

	if flushInterval < 0 {
		if _, ok := dst.(bfe_http.WriteFlusher); ok {
			// Note: Flush response header immediately
			if err := tracked.Flush(); err != nil {
				return newResponseCopyError(err, false, &clientClosed)
			}
			_, err := bfe_util.CopyWithoutBuffer(tracked, src)
			return newResponseCopyError(err, writeErr == nil, &clientClosed)
		}
	}

	copyDst := io.Writer(tracked)
	if flushInterval > 0 {
		if _, ok := dst.(bfe_http.WriteFlusher); ok {
			mlw := bfe_http.NewMaxLatencyWriter(tracked, flushInterval, nil)
			go mlw.FlushLoop()
			defer mlw.Stop()
			copyDst = mlw
		}
	}

	buf := p.bufferPool.GetBlock()
	defer p.bufferPool.PutBlock(buf)

	_, err := io.CopyBuffer(copyDst, src, buf)
	return newResponseCopyError(err, writeErr == nil, &clientClosed)
}

// writeErrorTracker records the first error of the wrapped writer so that
// copyResponse can tell a client write failure apart from an upstream read
// failure (issue #1474). Flush passes through to the wrapped writer when it
// is a WriteFlusher.
type writeErrorTracker struct {
	w   io.Writer
	err *error
}

func (t *writeErrorTracker) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil && *t.err == nil {
		*t.err = err
	}
	return n, err
}

func (t *writeErrorTracker) Flush() error {
	wf, ok := t.w.(bfe_http.WriteFlusher)
	if !ok {
		return nil
	}
	err := wf.Flush()
	if err != nil && *t.err == nil {
		*t.err = err
	}
	return err
}

// responseCopyError carries which side of the copy failed so the caller
// does not have to label every copy error as a client write error
// (issue #1474).
type responseCopyError struct {
	err      error // original copy error
	readSide bool  // true: src (upstream) read failed; false: dst (client) write failed
	// clientClosed is set when the cancelOnClientClose watcher fired: the
	// client went away and closed src, so a read error is a client-abort
	// consequence and must keep the client-abort semantics (issue #1352).
	clientClosed bool
}

func (e *responseCopyError) Error() string { return e.err.Error() }
func (e *responseCopyError) Unwrap() error { return e.err }

func newResponseCopyError(err error, readSide bool, clientClosed *int32) error {
	if err == nil {
		return nil
	}
	return &responseCopyError{
		err:          err,
		readSide:     readSide,
		clientClosed: atomic.LoadInt32(clientClosed) == 1,
	}
}

// isUpstreamDropErr reports whether a sendResponse error is an upstream
// read failure with the client still attached: the backend broke the
// response mid-stream (issue #1474), as opposed to a client abort.
func isUpstreamDropErr(err error) bool {
	var ce *responseCopyError
	if !errors.As(err, &ce) {
		return false
	}
	return ce.readSide && !ce.clientClosed
}

// isClientAbortConsequence reports whether a sendResponse error is the
// consequence of the client going away rather than a fault of its own: the
// cancelOnClientClose watcher fired, or the write to the client failed
// (issue #1473). A read-side error on src is collateral in both cases.
func isClientAbortConsequence(err error) bool {
	var ce *responseCopyError
	if !errors.As(err, &ce) {
		return false
	}
	return ce.clientClosed || !ce.readSide
}

// isClientCloseAfterComplete reports whether the client closed its side after
// the response had been fully delivered (issue #1473): the close watcher fired
// and the protocol terminal event had already been parsed. Only the watcher
// case qualifies — a failed write means the bytes may never have reached the
// client, which stays a client-write error.
func isClientCloseAfterComplete(err error, aiMeta *bfe_basic.AiBasicInfo) bool {
	var ce *responseCopyError
	if !errors.As(err, &ce) {
		return false
	}
	return ce.clientClosed && aiMeta != nil && aiMeta.IsResponseCompleted()
}

// Direction-correct access-log messages for copy errors caused by the client.
// The wrapped body-process text ("BodyProcessError: read tcp ...") pointed
// operators at the upstream side, which is exactly backwards (issue #1473).
const (
	errMsgClientClosed      = "client closed connection"
	errMsgClientWriteFailed = "client write failed"
)

// clientAbortErrMsg returns the access-log message for a copy error. Client
// side errors get a stable, direction-correct text; everything else keeps the
// raw error. The transport detail always stays in the log (logCopyError).
func clientAbortErrMsg(err error) string {
	var ce *responseCopyError
	if errors.As(err, &ce) {
		switch {
		case ce.clientClosed:
			return errMsgClientClosed
		case !ce.readSide:
			return errMsgClientWriteFailed
		}
	}
	return err.Error()
}

// logCopyError records which side of the response copy failed, so the raw
// transport error is still available after the access log switched to the
// direction-correct message (issue #1473).
func logCopyError(req *bfe_basic.Request, err error) {
	var ce *responseCopyError
	if !errors.As(err, &ce) {
		log.Logger.Info("sendResponse copy error, logid[%s], err[%v]", req.LogId, err)
		return
	}
	log.Logger.Info("sendResponse copy error, logid[%s], readSide[%v], clientClosed[%v], err[%v]",
		req.LogId, ce.readSide, ce.clientClosed, ce.err)
}

// recordCopyError attributes a failed response copy to the right side and
// records the outcome: an upstream drop (issue #1474), a client that closed
// after the response was fully delivered (issue #1473), or a client abort /
// write failure that keeps the historical client-write semantics (issue
// #1352).
func (p *ReverseProxy) recordCopyError(basicReq *bfe_basic.Request, res *bfe_http.Response,
	aiMeta *bfe_basic.AiBasicInfo, err error) {

	switch {
	case isUpstreamDropErr(err):
		// issue #1474: the upstream connection broke mid-response (e.g.
		// backend killed) while the client is still attached. Not a client
		// abort: mark the drop so the finish handler bills the forwarded
		// content, count it separately from client write errors, and let the
		// stream filter tell the client via an injected protocol error event.
		basicReq.ErrCode = bfe_basic.ErrBkReadRespBody
		p.proxyState.ErrBkReadRespBody.Inc(1)
		if shouldMarkUpstreamDropped(res, aiMeta) {
			aiMeta.MarkUpstreamDropped()
		}
	case isClientCloseAfterComplete(err, aiMeta):
		// issue #1473: the response was fully delivered (the protocol terminal
		// event had already been parsed) and the client closed its side before
		// the HTTP EOF. The read error is our own src.Close() consequence, not
		// a client abort and not a write failure: no err_code, no
		// ErrClientWrite, and the per-request marker the access log reports.
		aiMeta.ClientClosedAfterComplete = true
		p.proxyState.ReqAiClientClosedAfterComplete.Inc(1)
	default:
		// Client abort before the terminal event, a failed write, or any other
		// copy error: keep the existing client-write semantics (issue #1352).
		basicReq.ErrCode = bfe_basic.ErrClientWrite
		p.proxyState.ErrClientWrite.Inc(1)
	}

	if basicReq.ErrCode != nil {
		basicReq.ErrMsg = clientAbortErrMsg(err)
	}
	// Keep the raw transport detail (and which side failed) in the log: the
	// access log now carries a direction-correct message instead.
	logCopyError(basicReq, err)
}

func checkAllowRetry(retryLevel int, outreq *bfe_http.Request) bool {
	if retryLevel == cluster_conf.RetryGet {
		// if forward GET request error (eg. backend restart)
		if outreq.Method == "GET" && checkRequestWithoutBody(outreq) {
			return true
		}
	}
	return false
}

// checkRequestWithoutBody check whether request without entity body.
func checkRequestWithoutBody(req *bfe_http.Request) bool {
	// Note: RFC 2616 doesn't explicitly permit nor forbid an
	// entity-body on a GET request
	if req.Body == nil || req.Body == bfe_http.EofReader {
		return true
	}
	if body, ok := req.Body.(*bfe_spdy.RequestBody); ok {
		return body.Eof()
	}
	return false
}

func checkBackendStatus(outlierDetectionHttpCodeStr string, statusCode int) bool {
	if outlierDetectionHttpCodeStr == "" {
		return false
	}
	for _, code := range strings.Split(outlierDetectionHttpCodeStr, "|") {
		switch code {
		case "3xx", "4xx", "5xx":
			if strconv.Itoa(statusCode/100) == code[0:1] {
				return true
			}
		default:
			codeInt, err := strconv.Atoi(code)
			if err != nil {
				continue
			}
			if codeInt == statusCode {
				return true
			}
		}
	}
	return false
}

type BufferFiller interface {
	FillBuffer() error
}

// SelectTarget selects a target based on weight.
// The package level math/rand functions are safe for concurrent use, which
// matters here: selection runs on the per request goroutines.
func SelectTarget(targets []bfe_basic.AiRouteTarget) bfe_basic.AiRouteTarget {
	if len(targets) == 1 {
		return targets[0]
	}

	r := rand.Intn(100)
	sum := 0
	for _, target := range targets {
		sum += target.Weight
		if r < sum {
			return target
		}
	}
	return targets[len(targets)-1]
}

type aiForwardAttempt struct {
	ClusterName string
	Model       string
	IsFallback  bool
}

// buildAiForwardAttempts builds the forwarding attempt chain for one request:
//
//	[selected target] + [remaining targets, weight descending] + [fallbacks]
//
// The selected target is tried first; when it fails, the remaining weighted
// targets back each other up before the configured fallbacks, so a multi
// target rule degrades across its own clusters instead of jumping straight
// to fallbacks (aligned with Bifrost's load-balancing fallback semantics).
//
// The whole chain is deduplicated by (cluster_name, model): cross-group
// duplicates between targets and fallbacks are legal config (ai-gateway-api
// contract, 00-common.md §6) but must not be tried twice in one request.
// Model is compared by its final value; empty means pass-through.
func buildAiForwardAttempts(targets []bfe_basic.AiRouteTarget, selected bfe_basic.AiRouteTarget, fallbacks []bfe_basic.AiRouteFallback) []aiForwardAttempt {
	attempts := make([]aiForwardAttempt, 0, 1+len(targets)+len(fallbacks))
	seen := make(map[string]struct{}, 1+len(targets)+len(fallbacks))

	add := func(clusterName, model string, isFallback bool) {
		key := clusterName + "|" + model
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		attempts = append(attempts, aiForwardAttempt{
			ClusterName: clusterName,
			Model:       model,
			IsFallback:  isFallback,
		})
	}

	if selected.ClusterName != "" {
		add(selected.ClusterName, selected.Model, false)
	}

	// remaining targets serve as mutual fallback, higher weight first
	remaining := make([]bfe_basic.AiRouteTarget, 0, len(targets))
	for _, t := range targets {
		if t.ClusterName == selected.ClusterName && t.Model == selected.Model {
			continue
		}
		remaining = append(remaining, t)
	}
	sort.SliceStable(remaining, func(i, j int) bool {
		return remaining[i].Weight > remaining[j].Weight
	})
	for _, t := range remaining {
		add(t.ClusterName, t.Model, false)
	}

	for _, fb := range fallbacks {
		add(fb.ClusterName, fb.Model, true)
	}
	return attempts
}

// aiPrimaryErrorBodyLimit caps the primary error body retained across the
// fallback loop. Error payloads are small; the cap only guards against a
// misbehaving upstream pinning a large buffer for the whole chain.
const aiPrimaryErrorBodyLimit = 1 << 20

// aiPrimaryErrorSnapshot captures the primary attempt's error response
// before the fallback loop closes its body with the connection.
type aiPrimaryErrorSnapshot struct {
	status      int
	body        []byte
	contentType string
	retryAfter  string
}

// snapshotPrimaryError reads the primary attempt's error response into a
// snapshot. Returns nil when there is no response to surface (pure transport
// error): in that case the last attempt's result is kept by design, since
// the primary has nothing to say.
func snapshotPrimaryError(res *bfe_http.Response) *aiPrimaryErrorSnapshot {
	if res == nil || res.Body == nil {
		return nil
	}
	s := &aiPrimaryErrorSnapshot{
		status:      res.StatusCode,
		contentType: res.Header.Get("Content-Type"),
		retryAfter:  res.Header.Get("Retry-After"),
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, aiPrimaryErrorBodyLimit+1))
	if err != nil {
		log.Logger.Warn("ServeHTTPForAI: read primary error body failed: %v", err)
		return nil
	}
	if int64(len(body)) > aiPrimaryErrorBodyLimit {
		log.Logger.Warn("ServeHTTPForAI: primary error body exceeds %d, truncated", aiPrimaryErrorBodyLimit)
		body = body[:aiPrimaryErrorBodyLimit]
	}
	s.body = body
	return s
}

// rebuildPrimaryErrorResponse reconstructs a response from the primary
// snapshot. Only the client-meaningful headers are restored; upstream
// miscellaneous headers are not forwarded (no topology leak).
func rebuildPrimaryErrorResponse(s aiPrimaryErrorSnapshot) *bfe_http.Response {
	resp := new(bfe_http.Response)
	resp.StatusCode = s.status
	resp.Header = make(bfe_http.Header)
	resp.Header.Set("Server", "bfe")
	if s.contentType != "" {
		resp.Header.Set("Content-Type", s.contentType)
	}
	if s.retryAfter != "" {
		resp.Header.Set("Retry-After", s.retryAfter)
	}
	resp.Header.Set("Content-Length", strconv.Itoa(len(s.body)))
	resp.Body = io.NopCloser(bytes.NewReader(s.body))
	return resp
}

// ServeHTTPForAI processes AI gateway http request and sends http response.
func (p *ReverseProxy) ServeHTTPForAI(rw bfe_http.ResponseWriter, basicReq *bfe_basic.Request) (action int) {
	var err error
	var res *bfe_http.Response
	var hl *bfe_module.HandlerList
	var retVal int
	var req *bfe_http.Request = basicReq.HttpRequest
	var serverConf *bfe_route.ServerDataConf
	var writeTimer *time.Timer
	var eppClient *epp.EppClient
	var ok bool

	// declare ai-related vars at top to avoid goto jumping over declarations
	var aiResult *bfe_basic.AiRouteResult
	var aiMeta *bfe_basic.AiBasicInfo
	var selectedTarget bfe_basic.AiRouteTarget
	var attempts []aiForwardAttempt
	var lastCluster *bfe_cluster.BfeCluster
	var invokeErr error
	var bodyModel string
	var primarySnapshot *aiPrimaryErrorSnapshot
	var primaryCluster *bfe_cluster.BfeCluster
	var lastAttemptName string
	var affSess *aiTargetAffinitySession
	var servedIdx int
	var primaryStatus int

	isRedirect := false
	resFlushInterval := time.Duration(0)
	cancelOnClientClose := false

	timeoutReadClient := time.Duration(cluster_conf.DefaultReadClientTimeout) * time.Millisecond
	timeoutWriteClient := time.Duration(cluster_conf.DefaultWriteClientTimeout) * time.Millisecond
	timeoutReadClientAgain := time.Duration(cluster_conf.DefaultReadClientAgainTimeout) * time.Millisecond

	// get instance of BfeServer
	srv := p.server

	// set clientip of original user for request
	setClientAddr(basicReq)

	// Callback for HandleBeforeLocation
	hl = srv.CallBacks.GetHandlerList(bfe_module.HandleBeforeLocation)
	if hl != nil {
		retVal, res = hl.FilterRequest(basicReq)
		basicReq.HttpResponse = res
		switch retVal {
		case bfe_module.BfeHandlerClose:
			// close the connection directly (with no response)
			action = closeDirectly
			return
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			goto send_response
		case bfe_module.BfeHandlerRedirect:
			// make redirect
			Redirect(rw, req, basicReq.Redirect.Url, basicReq.Redirect.Code, basicReq.Redirect.Header)
			isRedirect = true
			basicReq.BfeStatusCode = basicReq.Redirect.Code
			goto send_response
		case bfe_module.BfeHandlerResponse:
			goto response_got
		}
	}

	// find product
	if err := srv.findProduct(basicReq); err != nil {
		basicReq.ErrCode = bfe_basic.ErrBkFindProduct
		basicReq.ErrMsg = err.Error()
		p.proxyState.ErrBkFindProduct.Inc(1)
		log.Logger.Info("FindProduct error[%s] host[%s] vip[%s] clientip[%s]", err.Error(),
			basicReq.HttpRequest.Host, basicReq.Session.Vip, basicReq.ClientAddr)

		// issue #1416: keep the connection reusable (same rationale as the
		// no-route 404 branch below).
		// issue #1441: gateway-synthesized failures carry the unified AiError
		// body (and the X-Bfe-Gw-Error gateway marker, so normalizeUpstreamError
		// skips them) instead of a bare empty-body 500.
		res = bfe_basic.NewAiError(bfe_basic.CodeBackendUnavailable, bfe_basic.TypeInternalError,
			"gateway could not determine a product/cluster for this request").CreateErrorResponse(basicReq)
		basicReq.BfeStatusCode = res.StatusCode
		goto response_got
	}

	// Callback for HandleFoundProduct
	hl = srv.CallBacks.GetHandlerList(bfe_module.HandleFoundProduct)
	if hl != nil {
		retVal, res = hl.FilterRequest(basicReq)
		basicReq.HttpResponse = res
		switch retVal {
		case bfe_module.BfeHandlerClose:
			// close the connection directly (with no response)
			action = closeDirectly
			return
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			goto send_response
		case bfe_module.BfeHandlerRedirect:
			// make redirect
			Redirect(rw, req, basicReq.Redirect.Url, basicReq.Redirect.Code, basicReq.Redirect.Header)
			isRedirect = true
			basicReq.BfeStatusCode = basicReq.Redirect.Code
			goto send_response
		case bfe_module.BfeHandlerResponse:
			goto response_got
		}
	}

	// AI Route Result Check
	aiResult = basicReq.GetAiRouteResult()
	if aiResult == nil {
		// AI gateway mode: no route hit, return 404
		basicReq.ErrCode = bfe_basic.ErrBkFindLocation
		basicReq.ErrMsg = "no ai route found"
		p.proxyState.ErrBkFindLocation.Inc(1)
		res = bfe_basic.CreateSpecifiedContentResp(basicReq, bfe_http.StatusNotFound,
			"text/plain", "AI route not found")
		// issue #1416: keep the client connection reusable. The response is
		// self-delimited (Content-Length set) and chunk_writer drains the
		// request body before writing response headers; closing here without
		// advertising "Connection: close" poisoned keep-alive reuse — the
		// second request on the pooled connection failed with EOF.
		goto response_got
	}

	aiMeta = basicReq.GetAiBasicInfo()

	// Callback for HandleAfterLocation
	hl = srv.CallBacks.GetHandlerList(bfe_module.HandleAfterLocation)
	if hl != nil {
		retVal, res = hl.FilterRequest(basicReq)
		basicReq.HttpResponse = res
		switch retVal {
		case bfe_module.BfeHandlerClose:
			// close the connection directly (with no response)
			action = closeDirectly
			return
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			goto send_response
		case bfe_module.BfeHandlerRedirect:
			// make redirect
			Redirect(rw, req, basicReq.Redirect.Url, basicReq.Redirect.Code, basicReq.Redirect.Header)
			isRedirect = true
			basicReq.BfeStatusCode = basicReq.Redirect.Code
			goto send_response
		case bfe_module.BfeHandlerResponse:
			goto response_got
		}
	}

	// AI Forward Loop
	serverConf = basicReq.SvrDataConf.(*bfe_route.ServerDataConf)

	// select primary target: per-request weighted random by default; when
	// global target affinity engages (see ai_route_target_affinity), a Redis
	// session binding decides instead.
	if len(aiResult.Targets) > 0 {
		selectedTarget, affSess = p.selectAiTarget(srv, basicReq, aiResult)
	}

	// build attempt list: selected target, then remaining targets as mutual
	// fallback (weight descending), then configured fallbacks; the chain is
	// deduplicated by (cluster_name, model)
	attempts = buildAiForwardAttempts(aiResult.Targets, selectedTarget, aiResult.Fallbacks)

	// ensure request body is rewindable before attempting fallbacks
	if len(attempts) > 1 && basicReq.HttpRequest.Body != nil {
		if isBatchPassthroughMode(aiMeta) {
			// batch/file traffic streams potentially large file bodies that
			// must never be buffered for retry: forward exactly once
			log.Logger.Debug("ServeHTTPForAI: batch/file mode, disable fallback")
			attempts = attempts[:1]
		} else if !prepareRequestBodyForRetry(basicReq.HttpRequest) {
			log.Logger.Warn("ServeHTTPForAI: request body is not rewindable, disable fallback")
			attempts = attempts[:1]
		}
	}

	// bodyModel tracks the model currently in the request body.
	// aiMeta.ClientModel was already extracted from the request body before
	// entering the reverse proxy, so we can use it as the initial value without
	// parsing the body again. Only this loop modifies the body model, so we
	// keep the value in a variable instead of parsing the body on every attempt.
	bodyModel = aiMeta.ClientModel

	servedIdx = -1    // index of the attempt that served the request; -1 when none did
	primaryStatus = 0 // status of the primary attempt's failure (0 = transport error, no response)

	for i, attempt := range attempts {
		lastAttemptName = attempt.ClusterName
		if i > 0 {
			// fallback attempt: reset request state
			if !p.resetRequestForRetry(basicReq) {
				log.Logger.Warn("ServeHTTPForAI: fallback aborted, request body cannot be rewound")
				break
			}
		}

		res, action, lastCluster, invokeErr, bodyModel = p.aiClusterInvoke(srv, serverConf, basicReq, rw, attempt, aiMeta, bodyModel)
		if invokeErr == nil && res != nil && res.StatusCode < 400 {
			// success: 2xx/3xx, stop fallback loop. Clear any reject reason
			// recorded by a failed attempt (e.g. MODEL_NOT_ALLOWED of an
			// earlier cluster, issue #1387) so the access log of a
			// successful request does not carry a stale reject reason.
			if aiMeta.AiAuthInfo.RejectReason != "" {
				aiMeta.AiAuthInfo.RejectReason = ""
				aiMeta.AiAuthInfo.RejectQuotaPlans = nil
			}
			servedIdx = i
			break
		}
		if i == 0 {
			primaryStatus = getResponseStatus(res)
		}

		// decide whether to try next fallback
		if i == len(attempts)-1 {
			// last attempt
			break
		}
		// issue #1387 sister card: a local rate limit rejection (ErrCode
		// marker, distinct from an upstream 429) must not trigger
		// cluster-level fallback.
		if basicReq.ErrCode == bfe_basic.ErrAiRateLimit {
			break
		}
		// issue #1482: an EPP admission refusal is a capacity decision about
		// this pool, not a fault of that cluster — falling back would just
		// queue the request elsewhere in the same saturated pool.
		if basicReq.ErrCode == bfe_basic.ErrEppRejected {
			break
		}
		if !shouldTriggerFallback(res, invokeErr, aiMeta.AuthStyle) {
			break
		}

		// log fallback
		log.Logger.Info("ServeHTTPForAI: fallback triggered, cluster[%s] err[%v] status[%d]",
			attempt.ClusterName, invokeErr, getResponseStatus(res))

		if res != nil {
			if i == 0 {
				// Record the primary attempt's error before its body is
				// closed: if the whole chain fails, the client gets the
				// PRIMARY error, not the last attempt's — a fallback's error
				// (e.g. model_not_found) must not mask the primary path's
				// real fault. A pure transport error on the primary (no
				// response) keeps the last attempt's result.
				primarySnapshot = snapshotPrimaryError(res)
				primaryCluster = lastCluster
			}
			res.Body.Close()
		}
	}

	// Target affinity settle: keep the binding when the affinity-selected
	// attempt served the request or when the client aborted (an abort says
	// nothing about the target); otherwise drop the binding and penalize the
	// failed target. attempts[0] is always the selected target.
	if affSess != nil && aiResult != nil {
		settleTargetAffinity(affSess, aiResult.TargetAffinity, servedIdx == 0,
			isAIClientAbort(basicReq.ErrCode), primaryStatus, srv.AIKeyAffinityRedis, p.proxyState)
	}

	// All attempts failed: surface the primary attempt's error instead of
	// the last attempt's. The snapshot exists only when the primary produced
	// a response and the chain moved on; a final success (2xx/3xx) is left
	// untouched. When the last attempt has no response at all (res == nil)
	// the primary's real error is still more truthful than the generic
	// gateway-side 502, so it is surfaced as well.
	if primarySnapshot != nil && (res == nil || res.StatusCode >= 400) {
		primaryStatus := primarySnapshot.status
		if res != nil {
			res.Body.Close()
		}
		res = rebuildPrimaryErrorResponse(*primarySnapshot)
		lastCluster = primaryCluster
		log.Logger.Info("ServeHTTPForAI: fallback exhausted, return primary error, primary_cluster[%s] status[%d], last_cluster[%s]",
			attempts[0].ClusterName, primaryStatus, lastAttemptName)
	}

	// The request body can no longer be rewound once the fallback loop
	// settles, so release the buffered request bodies now: a long-lived SSE
	// response must not keep the retry-buffer accounting (and the
	// TotalBodyBufferSize admission budget) occupied.
	basicReq.HttpRequest.ReleaseBodyBuffers()

	// Upstream error normalization (AIConf.NormalizeUpstreamError): rewrite
	// the final upstream error into the unified error catalog. Runs after
	// the fallback loop settles (never affects retry/fallback decisions)
	// and before any byte is written or the EPP filter wraps res.Body.
	if res != nil && aiMeta != nil {
		normalizeUpstreamError(res, lastCluster, aiMeta, p.proxyState)
	}

	basicReq.HttpResponse = res

	// Note: The runtime will not GC the objects referenced by basicReq.SvrDataConf until the request
	// has been processed. But the request may last a long time. It's better to remove the reference
	// to objects which are not used any more.
	basicReq.SvrDataConf = nil

	if err != nil || res == nil {
		eppclient := basicReq.GetContext(bal_gslb.REQ_CTX_EPP)
		if eppclient != nil {
			eppclient.(*epp.EppClient).Close()
			basicReq.SetContext(bal_gslb.REQ_CTX_EPP, nil)
		}

		basicReq.Stat.ResponseStart = time.Now()
		if isAIClientAbort(basicReq.ErrCode) {
			// The client is gone / the response could not be written: no body
			// can be delivered, so keep the legacy bare-500 record (issue
			// #1441 boundary: client-abort paths are out of scope).
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			res = bfe_basic.CreateInternalSrvErrResp(basicReq)
			goto response_got
		}

		// Gateway-side failure with a live client (no cluster found, backend
		// connect/transport error, ...): return the unified AiError body
		// instead of an empty-body 500 (issue #1441).
		res = aiGatewayFailureResponse(basicReq)
		basicReq.BfeStatusCode = res.StatusCode
		goto response_got
	}

	// set response-phase timeouts based on the last cluster used
	if lastCluster != nil {
		resFlushInterval = lastCluster.ResFlushInterval()
		cancelOnClientClose = lastCluster.CancelOnClientClose()
		timeoutWriteClient = lastCluster.TimeoutWriteClient()
		timeoutReadClientAgain = lastCluster.TimeoutReadClientAgain()
	}
	if resFlushInterval == 0 && basicReq.HttpRequest.Header.Get("Accept") == "text/event-stream" {
		if lastCluster != nil {
			resFlushInterval = lastCluster.DefaultSSEFlushInterval()
		}
	}

response_got:
	// Invariant guard: for any response about to be sent, HttpResponse must
	// be attached. See the identical guard in ServeHTTP.
	if res != nil && basicReq.HttpResponse == nil {
		basicReq.HttpResponse = res
	}
	if res != nil && res.IsSse {
		timeoutReadClient = -1
		p.setTimeout(bfe_basic.StageReadReqBody, basicReq.Connection, req, timeoutReadClient)

		timeoutWriteClient = -1
		cancelOnClientClose = true
		basicReq.IsSse = true
	}

	eppClient, ok = basicReq.GetContext(bal_gslb.REQ_CTX_EPP).(*epp.EppClient)
	if ok {
		basicReq.SetContext(bal_gslb.REQ_CTX_EPP, nil)
		eppClient.ProcRespHeader(res.Header, false)
		b := epp.NewEppResponseBodyFilter(res.Body, eppClient)
		res.Body = b
	}

	// timeout for write response to client
	// Note: we use io.Copy() to read from backend and write to client.
	// For avoid from blocking on client conn or backend conn forever,
	// we must timeout both conns after specified duration.
	p.setTimeout(bfe_basic.StageWriteClient, basicReq.Connection, req, timeoutWriteClient)
	writeTimer = time.AfterFunc(timeoutWriteClient, func() {
		if basicReq.Trans.Transport != nil {
			// TODO: process bfe_fcgi.Transport & bfe_http2.Transport
			switch t := basicReq.Trans.Transport.(type) {
			case *bfe_http.Transport:
				t.CancelRequest(req)
			default:
				// do nothing
			}
		}

	})
	defer writeTimer.Stop()

	// for read next request
	defer p.setTimeout(bfe_basic.StageEndRequest, basicReq.Connection, req, timeoutReadClientAgain)

	defer res.Body.Close()

	// Callback for HandleReadResponse
	hl = srv.CallBacks.GetHandlerList(bfe_module.HandleReadResponse)
	if hl != nil {
		retVal = hl.FilterResponse(basicReq, res)
		switch retVal {
		case bfe_module.BfeHandlerFinish:
			// close the connection after response
			action = closeAfterReply
			basicReq.BfeStatusCode = bfe_http.StatusInternalServerError
			goto send_response
		case bfe_module.BfeHandlerRedirect:
			// make redirect
			Redirect(rw, req, basicReq.Redirect.Url, basicReq.Redirect.Code, basicReq.Redirect.Header)
			isRedirect = true
			basicReq.BfeStatusCode = basicReq.Redirect.Code
			goto send_response
		}
	}

send_response:
	// send http response to client
	basicReq.Stat.ResponseStart = time.Now()

	if !isRedirect && res != nil {
		err = p.sendResponse(rw, res, resFlushInterval, cancelOnClientClose)
		if err != nil {
			// Note: for h2/spdy protocol, not close client conn when send
			// response error. h2/spdy module will close conn/stream properly
			if !CheckSupportMultiplex(basicReq.Session.Proto) {
				action = closeAfterReply
			}
			p.recordCopyError(basicReq, res, aiMeta, err)
		} else if shouldMarkAIStreamCompleted(res, aiMeta, err) {
			// issue #1415: the full SSE body was delivered and the upstream
			// closed cleanly. Streams whose upstream omits the protocol
			// termination event never reach MarkResponseCompleted via the
			// event path; clean EOF is the completion signal.
			aiMeta.MarkResponseCompleted()
		}
	}
	return
}

// shouldMarkAIStreamCompleted reports whether a fully delivered streaming
// (SSE) response completes the AI request for the billing gate. A nil copy
// error is the transport-level completion fact: chunked responses only EOF
// at the terminating chunk and fixed-length responses only EOF after
// Content-Length bytes, so copyResponse success means the upstream delivered
// everything. Protocol termination events ([DONE]/message_stop) mark
// completion earlier on the event path (issue #1352); this catches streams
// that end at a clean HTTP EOF without one (issue #1415) — the same
// "ends at EOF" yardstick the gemini adapter declares via StreamEndsAtEOF,
// applied to the billing completion gate for every protocol. Client aborts
// and mid-stream upstream drops surface as a copy error and never reach
// here, so the issue #1352 no-estimation-on-abort semantics are untouched.
func shouldMarkAIStreamCompleted(res *bfe_http.Response, aiMeta *bfe_basic.AiBasicInfo, copyErr error) bool {
	return copyErr == nil && res != nil && res.StatusCode == bfe_http.StatusOK &&
		res.IsSse && aiMeta != nil &&
		aiMeta.Mode != bfe_basic.ModeFile && aiMeta.Mode != bfe_basic.ModeBatch
}

// shouldMarkUpstreamDropped reports whether a copy-time upstream read error
// should mark the AI request as upstream-dropped (issue #1474): the status
// is a successful model call, the request is a billable AI mode, and the
// response had not already completed (a fully delivered stream keeps its
// issue #1415 clean-EOF semantics).
func shouldMarkUpstreamDropped(res *bfe_http.Response, aiMeta *bfe_basic.AiBasicInfo) bool {
	return res != nil && res.StatusCode == bfe_http.StatusOK && aiMeta != nil &&
		!aiMeta.IsResponseCompleted() &&
		aiMeta.Mode != bfe_basic.ModeFile && aiMeta.Mode != bfe_basic.ModeBatch
}

// stripProviderPrefix strips the configured provider/model prefix from model.
// It returns the stripped model and true when stripping succeeds; otherwise it
// returns the original model and false.
func stripProviderPrefix(model string, matchPrefix string) (string, bool) {
	if model == "" || !strings.HasPrefix(model, matchPrefix) {
		return model, false
	}

	stripped := strings.TrimPrefix(model, matchPrefix)
	if stripped == "" {
		log.Logger.Warn("Model %s stripped by prefix %s results in empty model, skip stripping",
			model, matchPrefix)
		return model, false
	}

	return stripped, true
}

// computeTargetModel calculates the final model name for a single AI forward
// attempt. It always starts from clientModel so that fallback clusters recompute
// from the original client value instead of inheriting the previous cluster's
// target model. The calculation order is:
//  1. attempt.Model override (if non-empty)
//  2. strip provider/model prefix according to aiConf
//  3. apply cluster model mapping according to aiConf
func computeTargetModel(clientModel string, attemptModel string, aiConf *cluster_conf.AIConf) string {
	targetModel := clientModel

	// apply model override from ai route target/fallback
	if attemptModel != "" {
		targetModel = attemptModel
	}

	// strip provider/model prefix according to cluster AIConf
	if aiConf != nil && aiConf.StripPrefix && aiConf.MatchPrefix != "" {
		if stripped, ok := stripProviderPrefix(targetModel, aiConf.MatchPrefix); ok {
			targetModel = stripped
		}
	}

	// apply cluster model mapping
	if aiConf != nil && aiConf.ModelMapping != nil && targetModel != "" {
		if mapped, ok := (*aiConf.ModelMapping)[targetModel]; ok {
			targetModel = mapped
		}
	}

	return targetModel
}

// maybeInjectStreamUsage injects stream_options.include_usage=true into an
// OpenAI-protocol streaming request body when the client did not set it, so
// the upstream returns the real final usage chunk (issue #1398). It reports
// whether the body was modified. Injection failures (body not bufferable,
// non-JSON body) pass through unchanged.
func maybeInjectStreamUsage(basicReq *bfe_basic.Request, aiMeta *bfe_basic.AiBasicInfo, enabled bool) bool {
	if !enabled || basicReq == nil || basicReq.OutRequest == nil || aiMeta == nil {
		return false
	}
	if aiMeta.AuthStyle != bfe_basic.AuthStyleOpenAI {
		return false
	}
	// Chat/completions streaming only: the Responses API already reports its
	// final usage in response.completed (issue #1381), and Anthropic streams
	// carry their final usage in message_delta.
	if aiMeta.Mode != bfe_basic.ModeChat && aiMeta.Mode != bfe_basic.ModeCompletion {
		return false
	}
	bodyAccessor, err := basicReq.OutRequest.GetBodyAccessor()
	if err != nil || bodyAccessor == nil {
		return false
	}
	body, all := bodyAccessor.GetBytes()
	if !all || len(body) == 0 {
		if !all {
			// The body exceeded Server.AccessibleBodySize, so it cannot be
			// rewritten whole and the upstream may return no usage at all: make
			// the skipped injection visible instead of silently degrading the
			// billing (issue #1468 amplifier).
			log.Logger.Warn("inject stream_options.include_usage skipped: request body "+
				"exceeds AccessibleBodySize (%d bytes buffered)", len(body))
		}
		return false
	}
	if !gjson.GetBytes(body, "stream").Bool() {
		return false
	}
	// Never override an explicit client choice (including explicit false).
	if gjson.GetBytes(body, "stream_options.include_usage").Exists() {
		return false
	}
	newBody, err := sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		log.Logger.Warn("inject stream_options.include_usage failed: %v", err)
		return false
	}
	bodyAccessor.SetBytes(newBody, false)
	return true
}

// applyAIUpstreamAcceptEncoding rewrites the Accept-Encoding of an AI upstream
// request so that content negotiation stays inside the coding set the gateway
// can decode (issue #1468).
//
// Why: a compressed SSE body is forwarded verbatim, and its usage is parsed from
// a decompressed copy. A coding the gateway cannot decode therefore leaves
// cache_read_tokens at 0 and bills the whole prompt at the input price. Narrowing
// the negotiation closes that path instead of adding decoders for every coding
// an upstream may pick.
//
// The outbound header map aliases the inbound one (see the shallow copy in
// doSingleAIForward), so it is cloned before any mutation: the client request,
// the access log, the cache and mod_compress keep seeing the original value.
func applyAIUpstreamAcceptEncoding(outreq *bfe_http.Request, mode string) {
	if outreq == nil {
		return
	}

	switch bfe_conf.NormalizeAIUpstreamAcceptEncoding(mode) {
	case bfe_conf.AIUpstreamAcceptEncodingOff:
		return
	case bfe_conf.AIUpstreamAcceptEncodingIdentity:
		// No compression at all: the plaintext SSE path parses usage directly
		// (diagnostics / escape hatch).
		setOutboundAcceptEncoding(outreq, "identity")
		return
	}

	value, changed := narrowAcceptEncoding(outreq.Header.Get("Accept-Encoding"))
	if !changed {
		return
	}
	setOutboundAcceptEncoding(outreq, value)
}

// setOutboundAcceptEncoding writes the header on a detached copy of the map.
func setOutboundAcceptEncoding(outreq *bfe_http.Request, value string) {
	if outreq.Header.Get("Accept-Encoding") == value {
		return
	}
	outreq.Header = outreq.Header.Clone()
	outreq.Header.Set("Accept-Encoding", value)
}

// narrowAcceptEncoding intersects a client Accept-Encoding value with the codings
// the gateway can decode, preserving q values. It reports whether anything was
// dropped: an empty intersection also reports false, because a gateway must never
// answer with a coding the client did not accept — such a request is forwarded
// unchanged and simply falls back to the usage estimate.
func narrowAcceptEncoding(clientValue string) (string, bool) {
	if clientValue == "" {
		return "", false
	}

	kept := make([]string, 0, 4)
	dropped := false
	for _, item := range strings.Split(clientValue, ",") {
		coding, params := splitAcceptEncodingItem(item)
		if coding == "" {
			dropped = true
			continue
		}
		if q, ok := acceptEncodingQ(params); ok && q <= 0 {
			// q=0 refuses the coding, so dropping it is equivalent.
			dropped = true
			continue
		}
		if coding == "*" {
			// A wildcard accepts anything, so it is replaced by the explicit
			// decodable set (keeping its q value).
			for _, c := range bfe_util.SupportedContentEncodings() {
				kept = append(kept, c+params)
			}
			dropped = true
			continue
		}
		if !bfe_util.CanDecodeContentEncoding(coding) {
			dropped = true
			continue
		}
		kept = append(kept, coding+params)
	}

	if !dropped || len(kept) == 0 {
		return "", false
	}
	return strings.Join(kept, ", "), true
}

// splitAcceptEncodingItem splits one Accept-Encoding list item into its
// lower-cased coding and its parameters (with the leading ';'), e.g.
// "gzip;q=0.5" -> ("gzip", ";q=0.5").
func splitAcceptEncodingItem(item string) (coding, params string) {
	item = strings.TrimSpace(item)
	if item == "" {
		return "", ""
	}
	if i := strings.IndexByte(item, ';'); i >= 0 {
		return strings.ToLower(strings.TrimSpace(item[:i])), item[i:]
	}
	return strings.ToLower(item), ""
}

// acceptEncodingQ extracts the q value from an Accept-Encoding item's
// parameters.
func acceptEncodingQ(params string) (float64, bool) {
	for _, param := range strings.Split(params, ";") {
		param = strings.TrimSpace(param)
		if len(param) < 3 || (param[0] != 'q' && param[0] != 'Q') || param[1] != '=' {
			continue
		}
		if q, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil {
			return q, true
		}
	}
	return 0, false
}

// sanitizeOutboundCredentials enforces issue #1447: an outbound request that
// carries a gateway-injected credential must carry exactly that one. The
// outbound header map aliases the inbound one (see the shallow copy in
// doSingleAIForward), so the map is detached before deleting anything — the
// client credential must stay intact on the inbound request (auth, billing,
// access-log masking and the key-affinity session id all read it). It returns
// the dropped header names so the caller can log them (names only, never
// values).
func sanitizeOutboundCredentials(outreq *bfe_http.Request, keep string) []string {
	foreign := modelprotocol.ForeignCredentialHeaders(outreq.Header, keep)
	if len(foreign) == 0 {
		return nil
	}
	outreq.Header = outreq.Header.Clone()
	modelprotocol.RemoveForeignCredentialHeaders(outreq.Header, keep)
	return foreign
}

// doSingleAIForward performs a single AI forward attempt with the given key.
func (p *ReverseProxy) doSingleAIForward(srv *BfeServer, cluster *bfe_cluster.BfeCluster,
	basicReq *bfe_basic.Request, rw bfe_http.ResponseWriter,
	attempt aiForwardAttempt, aiMeta *bfe_basic.AiBasicInfo,
	selectedKey cluster_conf.AIKey, bodyModel string) (
	res *bfe_http.Response, action int, err error, newBodyModel string) {

	req := basicReq.HttpRequest

	// Detect request protocol/auth style if not already identified.
	if aiMeta.AuthStyle == bfe_basic.AuthStyleUnknown || aiMeta.AuthStyle == "" {
		aiMeta.AuthStyle = bfe_basic.DetectAuthStyle(basicReq)
	}

	// Protocol selection is per-request: pick the adapter matching the
	// request auth style (unknown styles fall back to the openai adapter).
	adapter := modelprotocol.Get(aiMeta.AuthStyle)

	// Reject if the cluster provider does not support the request protocol.
	if cluster.AIConf != nil && !clusterSupportsAuthStyle(cluster.AIConf.ModelProtocols, aiMeta.AuthStyle) {
		err := bfe_basic.NewAiError(
			bfe_basic.CodeProviderProtocolMismatch,
			bfe_basic.TypeInvalidRequestError,
			fmt.Sprintf("request protocol %s not supported by cluster provider (model_protocols=%v)",
				aiMeta.AuthStyle, cluster.AIConf.ModelProtocols),
		)
		return err.CreateErrorResponse(basicReq), keepAlive, nil, bodyModel
	}

	// prepare out request to downstream RS backend
	outreq := new(bfe_http.Request)
	*outreq = *req // includes shallow copies of maps, but okay
	basicReq.OutRequest = outreq

	// Rewrite upstream path per provider protocol config (AIConf.ProtocolPaths):
	// standard /v1/... entry paths are mapped to the provider-specific base path
	// of the detected protocol. The rewrite goes to a private URL copy, so the
	// inbound request path stays original and every cluster attempt (including
	// route-level fallback) recomputes from it.
	applyAIProtocolPathRewrite(outreq, aiMeta.AuthStyle, cluster.AIConf)

	// set http proto for out request
	httpProtoSet(outreq)
	// remove hop-by-hop headers
	hopByHopHeaderRemove(outreq, req)

	// issue #1468: keep the upstream content negotiation inside the coding set
	// the gateway can decode, so a compressed streaming response still yields a
	// parseable usage. Runs after the hop-by-hop removal so a coding advertised
	// through the Connection header is already gone.
	applyAIUpstreamAcceptEncoding(outreq, srv.Config.Server.AIUpstreamAcceptEncoding)

	if cluster.DisableHostHeader {
		// if cluster.DisableHostHeader is true, del outreq.Host
		outreq.Host = ""
	}

	// Calculate the final model in order: route target/fallback override ->
	// provider/model prefix stripping -> cluster model mapping. Then write it
	// to the request body only when it differs from the current body value.
	// Always start from ClientModel for every cluster attempt, so fallbacks
	// recompute the target model from the original client value.
	targetModel := computeTargetModel(aiMeta.ClientModel, attempt.Model, cluster.AIConf)

	// record the final target model for this cluster attempt
	aiMeta.TargetModel = targetModel

	// issue #1387 & sister card: fire the AI forwarding stage callback with
	// the target model resolved. mod_ai_token_auth re-validates the key
	// allow/block lists and mod_ai_rate_limit runs the policy limit checks,
	// both against the resolved target model; registration order keeps the
	// allow/block check before rate limiting. A local rejection returned here
	// never reaches the backend.
	if hl := srv.CallBacks.GetHandlerList(bfe_module.HandleAfterAITargetModel); hl != nil {
		retVal, cbRes := hl.FilterRequest(basicReq)
		basicReq.HttpResponse = cbRes
		switch retVal {
		case bfe_module.BfeHandlerClose:
			return cbRes, closeDirectly, nil, bodyModel
		case bfe_module.BfeHandlerFinish:
			// module contract: close the connection after response
			return cbRes, closeAfterReply, nil, bodyModel
		case bfe_module.BfeHandlerResponse:
			// issue #1416: use the response and keep the connection reusable
			// (self-delimited response; chunk_writer drains the request body).
			return cbRes, keepAlive, nil, bodyModel
		}
	}

	// bodyModel is cached by the caller and updated here only when we actually
	// change the body, so we avoid parsing the request body on every attempt.
	// issue #1426: batch/file passthrough and non-JSON bodies are never
	// rewritten; aiMeta.TargetModel was already recorded above for logging.
	newBodyModel = bodyModel
	if shouldRewriteBodyModel(aiMeta, outreq.Header, targetModel, bodyModel) {
		if err := condition.ReqBodyJsonSet(basicReq, "model", targetModel); err != nil {
			log.Logger.Warn("Failed to set model in request body: %s", err)
		} else {
			// outreq body already changed, need reset Content-Length
			if outreq.ContentLength >= 0 {
				outreq.ContentLength = -1
				outreq.Header.Del("Content-Length")
			}
			// Also reset the original request's Content-Length so that fallback/retry
			// creates a new outreq with consistent body length.
			if basicReq.HttpRequest != nil && basicReq.HttpRequest.ContentLength >= 0 {
				basicReq.HttpRequest.ContentLength = -1
				basicReq.HttpRequest.Header.Del("Content-Length")
			}
			newBodyModel = targetModel
		}
	}

	// issue #1398: for OpenAI streaming chat completions without an explicit
	// client-side stream_options.include_usage, inject it so the upstream
	// returns the real final usage chunk. Without it such streams end at
	// [DONE] with no usage at all and fall into the request-finish reset,
	// silently zeroing both statistics and billing.
	if maybeInjectStreamUsage(basicReq, aiMeta, srv.Config.Server.InjectStreamUsage) {
		if outreq.ContentLength >= 0 {
			outreq.ContentLength = -1
			outreq.Header.Del("Content-Length")
		}
		if basicReq.HttpRequest != nil && basicReq.HttpRequest.ContentLength >= 0 {
			basicReq.HttpRequest.ContentLength = -1
			basicReq.HttpRequest.Header.Del("Content-Length")
		}
	}

	// Provider-level compensating normalization (AIConf.EnsureReasoningContent):
	// fill an empty reasoning_content inside the upstream validation window.
	// Runs after the HandleAfterAITargetModel callbacks and after the model
	// rewrite, both of which may rewrite the body.
	reasoningPatched := p.ensureReasoningContent(basicReq, outreq, cluster.AIConf, aiMeta)

	// apply cluster.AIConf (api key, provider, cost currency)
	if cluster.AIConf != nil {
		if cluster.AIConf.Provider != "" {
			aiMeta.Provider = cluster.AIConf.Provider
		}
		if cluster.AIConf.ModelTable != nil && cluster.AIConf.ModelTable.Currency != "" {
			aiMeta.CostCurrency = cluster.AIConf.ModelTable.Currency
		}
		aiMeta.AppendClusterKeyName(cluster.Name, selectedKey.Name)
		if selectedKey.Key != "" {
			// record the injected credential: pattern source for upstream
			// error redaction; must never be logged
			aiMeta.UpstreamKey = selectedKey.Key
		}
		if selectedKey.Key != "" {
			// issue #1447: the gateway owns the upstream credential from here
			// on, so the client's credential headers must not survive into the
			// outbound request. Upstreams pick the credential by their own
			// provider-private priority (kimi prefers x-api-key over
			// Authorization), so a residual client header silently overrides
			// the injected one and the resulting 401 is charged to this key.
			if dropped := sanitizeOutboundCredentials(outreq, adapter.CredentialHeader()); len(dropped) > 0 {
				log.Logger.Info("doSingleAIForward: drop client credential headers %v for cluster[%s], injected credential is %s",
					dropped, cluster.Name, adapter.CredentialHeader())
			}
			if err := adapter.InjectAuth(outreq, selectedKey.Key); err != nil {
				log.Logger.Warn("doSingleAIForward: inject auth failed: %v", err)
			}
		}
	}

	// Inject protocol-specific supplementary headers (e.g. anthropic-version
	// for Anthropic style requests) if not already present on the request.
	for k, v := range adapter.ExtraHeaders() {
		if outreq.Header.Get(k) == "" {
			outreq.Header.Set(k, v)
		}
	}

	// invoke cluster to get response
	res, action, err = p.clusterInvoke(srv, cluster, basicReq, rw)

	// Contract-reversal signal: the body was patched for this attempt and the
	// upstream still answered 400. Counted before the fallback decision so the
	// signal survives a later attempt that succeeds.
	if reasoningPatched && res != nil && res.StatusCode == 400 {
		incStateCounter(p.proxyState.ReasoningStill400)
	}

	return res, action, err, newBodyModel
}

func (p *ReverseProxy) aiClusterInvoke(srv *BfeServer, serverConf *bfe_route.ServerDataConf,
	basicReq *bfe_basic.Request, rw bfe_http.ResponseWriter,
	attempt aiForwardAttempt, aiMeta *bfe_basic.AiBasicInfo, bodyModel string) (
	res *bfe_http.Response, action int, cluster *bfe_cluster.BfeCluster, err error, newBodyModel string) {

	req := basicReq.HttpRequest
	newBodyModel = bodyModel

	// update route info
	basicReq.Route.ClusterName = attempt.ClusterName
	basicReq.Backend.ClusterName = attempt.ClusterName

	// look up for cluster
	cluster, err = serverConf.ClusterTable.Lookup(attempt.ClusterName)
	if err != nil {
		log.Logger.Warn("no cluster for %s", attempt.ClusterName)
		basicReq.Stat.ResponseStart = time.Now()
		basicReq.ErrCode = bfe_basic.ErrBkNoCluster
		basicReq.ErrMsg = err.Error()
		p.proxyState.ErrBkNoCluster.Inc(1)
		// issue #1416: keepAlive — the caller turns nil res into an internal
		// 500 response; closing here would poison keep-alive reuse (see the
		// no-route 404 branch in ServeHTTPForAI).
		return nil, keepAlive, nil, err, newBodyModel
	}

	// set deadline to finish read client request body
	timeoutReadClient := cluster.TimeoutReadClient()

	if basicReq.IsSse {
		timeoutReadClient = -1
	}

	p.setTimeout(bfe_basic.StageReadReqBody, basicReq.Connection, req, timeoutReadClient)

	// no api keys configured, skip key injection
	if cluster.AIConf == nil || len(cluster.AIConf.Keys) == 0 {
		res, action, err, newBodyModel = p.doSingleAIForward(srv, cluster, basicReq, rw, attempt, aiMeta, cluster_conf.AIKey{}, newBodyModel)
		return res, action, cluster, err, newBodyModel
	}

	policy := defaultAIKeyPolicy()
	if cluster.AIConf.KeyPolicy != nil {
		policy = *cluster.AIConf.KeyPolicy
	}

	keys := cluster.AIConf.Keys

	// ensure request body is rewindable when key-level retry is possible
	keyRetryEnabled := policy.MaxRetries > 0
	if keyRetryEnabled && isBatchPassthroughMode(aiMeta) {
		// batch/file traffic streams potentially large file bodies: no key-level retry
		log.Logger.Debug("aiClusterInvoke: batch/file mode, disable key-level retry for cluster[%s]",
			attempt.ClusterName)
		keyRetryEnabled = false
		policy.MaxRetries = 0
	}
	if keyRetryEnabled {
		if !prepareRequestBodyForRetry(basicReq.HttpRequest) {
			log.Logger.Warn("aiClusterInvoke: request body is not rewindable, disable key-level retry for cluster[%s]",
				attempt.ClusterName)
			keyRetryEnabled = false
			policy.MaxRetries = 0
		}
	}

	state := newAIKeyAttemptState()
	// slotFullSet tracks which eligible Keys have had their concurrent
	// session slot (AIConf.MaxConcurrencyPerKey) refused for this request;
	// when every eligible Key is in it, the request yields the synthetic 429
	// (see the acquire block below) instead of spinning the retry loop.
	slotFullSet := make(map[int]struct{})

	// Session affinity state (binding/penalty) is core forwarding logic; the
	// Redis handle is owned by the server (see initAIKeyAffinityRedis), not
	// borrowed from any module. Unconfigured (nil) means affinity is disabled.
	redisClient := srv.AIKeyAffinityRedis
	sessionID := clientKeySessionID(basicReq)
	// slotSessionID is the identity recorded in the per-Key concurrency slot
	// set. An empty ClientKeyId (defensive: token auth guarantees one)
	// degrades to one request-level anonymous identity per aiClusterInvoke.
	slotSessionID := sessionID
	if slotSessionID == "" {
		slotSessionID = fmt.Sprintf("anon-%d", atomic.AddUint64(&aiKeyConcAnonSeq, 1))
	}
	// batch/file operations chain to the upstream key recorded by
	// mod_ai_batch (batch-level affinity, independent of client affinity).
	// Key selection happens before the HandleAfterAITargetModel callbacks
	// (where mod_ai_batch classifies the operation), so derive the hint here
	// when the module has not run yet.
	batchHint := basicReq.GetAiBatchRouteHint()
	if batchHint == nil && isBatchPassthroughMode(aiMeta) {
		if op := bfe_basic.ClassifyBatchOp(basicReq.HttpRequest.Method, basicReq.HttpRequest.URL.Path); op != "" {
			batchHint = &bfe_basic.AiBatchRouteHint{
				BatchId: bfe_basic.BatchPathBatchId(basicReq.HttpRequest.URL.Path),
				FileId:  bfe_basic.BatchPathFileId(basicReq.HttpRequest.URL.Path),
			}
			// the create path carries no file id; the referenced input file
			// is in the (buffered) request body and chains upload -> create
			if op == bfe_basic.BatchOpCreate {
				batchHint.FileId = bfe_basic.ExtractBatchInputFileId(basicReq)
			}
			basicReq.SetAiBatchRouteHint(batchHint)
		}
	}
	boundName := ""

	var lastErr error
	var idx int
	var key cluster_conf.AIKey
	var ok bool
	keepKey := false
	for retry := 0; retry <= policy.MaxRetries; retry++ {
		if retry > 0 {
			if aiMeta != nil {
				aiMeta.IncrementRetryCount()
			}
			// rewind body before retrying with another key
			if !rewindRequestBody(basicReq.HttpRequest) {
				log.Logger.Warn("aiClusterInvoke: failed to rewind request body, abort key-level retry for cluster[%s]",
					attempt.ClusterName)
				break
			}
			backoff := calcBackoff(policy.RetryBackoffInitial, policy.RetryBackoffMax, retry)
			time.Sleep(backoff)
		}

		if !keepKey {
			idx, key, boundName, ok = chooseAIKeyWithAffinity(cluster.Name, keys, policy, state, redisClient, sessionID, p.proxyState, batchHint)
			if !ok {
				// Issue #1440: no usable key could be selected (all penalized /
				// weight 0 / dead). Return a synthetic 429 so the outer fallback
				// decision can act on a decidable result: a configured fallback
				// cluster is tried, and without one the client gets a retryable
				// 429 instead of an opaque 500. The unified AiError form marks
				// the response as gateway-generated (X-Bfe-Gw-Error), so
				// normalizeUpstreamError leaves it alone.
				// Issue #1441: the unified body carries error.code
				// (NO_AVAILABLE_KEY, 429/rate_limit_error), a Retry-After hint
				// and err_code attribution. The ErrCode sentinel is deliberately
				// NOT ErrAiRateLimit: that would suppress cluster fallback (the
				// local-RL short-circuit in ServeHTTPForAI).
				// The hint uses the 429 penalty TTL, i.e. the same source as the
				// write side: it means "longest remaining wait of a penalized
				// Key under the current config", not an exact remaining time
				// (an exact value needs PTTL, deferred to phase 2).
				log.Logger.Warn("aiClusterInvoke: all ai keys exhausted for cluster[%s], return synthetic 429", attempt.ClusterName)
				retryAfter := policy.SessionAffinityPenaltyTTL429
				if retryAfter <= 0 {
					// defensive: a policy built without AIKeyPolicyCheck
					retryAfter = 60
				}
				res = bfe_basic.NewAiErrorWithDetails(bfe_basic.CodeNoAvailableKey, bfe_basic.TypeRateLimitError,
					"no available upstream api key for this cluster",
					&bfe_basic.AiErrorDetail{Model: attempt.Model, RetryAfterSeconds: retryAfter},
				).CreateErrorResponse(basicReq)
				res.Header.Set("Retry-After", strconv.Itoa(retryAfter))
				basicReq.ErrCode = bfe_basic.ErrAiNoAvailableKey
				basicReq.ErrMsg = "no available upstream api key"
				return res, action, cluster, nil, newBodyModel
			}

			log.Logger.Info("aiClusterInvoke: select ai key [name=%s weight=%d] for cluster[%s]",
				key.Name, key.Weight, attempt.ClusterName)

			// Per-Key concurrent session limit (AIConf.MaxConcurrencyPerKey):
			// a full slot rotates this Key for the current request exactly
			// like a 429, but writes no penalty and deletes no affinity
			// binding (a full cap is not an upstream failure). A session
			// already holding a slot (binding hit or keepKey retry) always
			// passes: the acquire script's ZSCORE branch refreshes its
			// expiry, so affinity is never defeated by the limit itself.
			if limit := cluster.AIConf.MaxConcurrencyPerKey; limit > 0 && redisClient != nil {
				if !acquireAIKeySessionSlot(redisClient, cluster.Name, key.Name, slotSessionID,
					policy.SessionAffinityRedisPrefix, limit, policy.SessionAffinityTTL, p.proxyState) {
					state.usedSet[idx] = struct{}{}
					slotFullSet[idx] = struct{}{}
					p.proxyState.ReqAiKeyConcurrencyLimited.Inc(1)
					log.Logger.Info("aiClusterInvoke: ai key [name=%s] session slots full (%d), rotate",
						key.Name, limit)
					// The binding-miss path of chooseAIKeyWithAffinity has
					// already written a fresh binding for this session;
					// drop it, otherwise the next round re-selects this
					// full Key through the binding-hit path (which ignores
					// usedSet) and the loop never makes progress. A
					// pre-existing binding (boundName != "") is always for
					// a slot the session itself holds, which the acquire
					// refresh branch never refuses.
					if boundName == "" && sessionID != "" {
						if err := redisDeleteBinding(cluster.Name, sessionID, policy, redisClient); err != nil {
							p.proxyState.ReqAiKeyAffinityRedisErr.Inc(1)
						}
					}
					if allEligibleKeysSlotFull(keys, state, slotFullSet) {
						// Every eligible Key is full: same synthetic-429
						// contract as key exhaustion (issue #1440) — a
						// decidable result that triggers cluster fallback.
						// Retry-After uses the binding idle timeout: a slot
						// frees when some session idles out, within TTL.
						retryAfter := policy.SessionAffinityTTL
						if retryAfter <= 0 {
							retryAfter = 60
						}
						log.Logger.Warn("aiClusterInvoke: all ai keys session slots full for cluster[%s], return synthetic 429", attempt.ClusterName)
						res = newNoAvailableKey429Resp(basicReq, attempt.Model, retryAfter,
							"no available upstream api key (session slots full)")
						basicReq.ErrCode = bfe_basic.ErrAiNoAvailableKey
						basicReq.ErrMsg = "no available upstream api key (session slots full)"
						return res, action, cluster, nil, newBodyModel
					}
					keepKey = false
					continue
				}
			}
		}
		keepKey = false

		res, action, err, newBodyModel = p.doSingleAIForward(srv, cluster, basicReq, rw, attempt, aiMeta, key, newBodyModel)

		lastErr = err
		statusCode := 0
		if res != nil {
			statusCode = res.StatusCode
		}

		// success: stop key-level retry
		if err == nil && statusCode < 400 {
			if policy.SessionAffinity && redisClient != nil && sessionID != "" && key.Name != boundName {
				if err := redisSetBinding(cluster.Name, sessionID, key.Name, policy, redisClient); err != nil {
					log.Logger.Warn("aiClusterInvoke: redis set binding error[%v]", err)
					p.proxyState.ReqAiKeyAffinityRedisErr.Inc(1)
				} else {
					p.proxyState.ReqAiKeyAffinityRebind.Inc(1)
				}
			}
			return res, action, cluster, nil, newBodyModel
		}

		// issue #1387 sister card: a local rate limit rejection is not a
		// provider-key problem; stop key rotation and return as-is (no used
		// marking, no session-affinity penalty).
		if basicReq.ErrCode == bfe_basic.ErrAiRateLimit {
			return res, action, cluster, nil, newBodyModel
		}

		// Request-phase body-process rejection (content audit REJECT, SC35
		// TC-02): a deterministic policy rejection, not a transient backend
		// failure. Mirror the non-AI path (clusterInvoke WriteRequestError/
		// BPError branch): no used/dead marking, no session-affinity
		// penalty, no key-level retry. ErrBkBodyProcess keeps the business
		// 500 contract via aiGatewayFailureResponse instead of the 502
		// BACKEND_UNAVAILABLE backend contract.
		var bpErr *mod_body_process.BPError
		if errors.As(err, &bpErr) {
			basicReq.ErrCode = bfe_basic.ErrBkBodyProcess
			basicReq.ErrMsg = err.Error()
			p.proxyState.ErrBkBodyProcess.Inc(1)
			log.Logger.Info("aiClusterInvoke: request rejected by body process [%s], no key retry", err)
			return res, action, cluster, err, newBodyModel
		}

		// classify failure
		switch {
		case statusCode == 429:
			// rate limit: mark key as used and rotate to another key
			state.usedSet[idx] = struct{}{}
			if cluster.AIConf.MaxConcurrencyPerKey > 0 {
				// Failure-driven unbind: this session rotates away, so free
				// its concurrency slot on this Key immediately instead of
				// waiting for the slot TTL.
				releaseAIKeySessionSlot(redisClient, cluster.Name, key.Name, slotSessionID,
					policy.SessionAffinityRedisPrefix, policy.SessionAffinityTTL, p.proxyState)
			}
			if policy.SessionAffinity && policy.SessionAffinityPenaltyEnable && redisClient != nil {
				setKeyPenalty(cluster.Name, key.Name, "429", policy.SessionAffinityPenaltyTTL429, policy, redisClient)
				if sessionID != "" {
					redisDeleteBinding(cluster.Name, sessionID, policy, redisClient)
				}
			}
			log.Logger.Info("aiClusterInvoke: ai key [name=%s] rate limited (429), rotate, penalty_ttl=%ds",
				key.Name, policy.SessionAffinityPenaltyTTL429)
		case statusCode == 401 || statusCode == 402 || statusCode == 403:
			// auth failure: mark key as dead
			state.deadSet[idx] = struct{}{}
			if cluster.AIConf.MaxConcurrencyPerKey > 0 {
				// Failure-driven unbind: free the session slot immediately.
				releaseAIKeySessionSlot(redisClient, cluster.Name, key.Name, slotSessionID,
					policy.SessionAffinityRedisPrefix, policy.SessionAffinityTTL, p.proxyState)
			}
			if policy.SessionAffinity && policy.SessionAffinityPenaltyEnable && redisClient != nil {
				setKeyPenalty(cluster.Name, key.Name, fmt.Sprintf("%d", statusCode), policy.SessionAffinityPenaltyTTLAuth, policy, redisClient)
				if sessionID != "" {
					redisDeleteBinding(cluster.Name, sessionID, policy, redisClient)
				}
			}
			log.Logger.Info("aiClusterInvoke: ai key [name=%s] auth failed (%d), dead, penalty_ttl=%ds",
				key.Name, statusCode, policy.SessionAffinityPenaltyTTLAuth)
		case statusCode >= 500 || err != nil:
			// transient server failure or connection error:
			// keep current key selected for next retry (with backoff)
			keepKey = true
			log.Logger.Info("aiClusterInvoke: ai key [name=%s] transient failure [status=%d err=%v], retry same key",
				key.Name, statusCode, err)
		default:
			// batch/file 404: for channel-type providers the resource lives
			// on another upstream key. Delete the stale batch bindings and
			// penalize the key briefly so subsequent operations rebind; the
			// client sees this 404 and may retry (GET is idempotent, cancel
			// is provider-idempotent).
			if statusCode == 404 && isBatchPassthroughMode(aiMeta) {
				if redisClient != nil && batchHint != nil {
					redisDeleteBatchBindings(cluster.Name, batchHint, redisClient)
					if policy.SessionAffinityPenaltyEnable {
						setKeyPenalty(cluster.Name, key.Name, "404-batch", 60, policy, redisClient)
					}
				}
				if cluster.AIConf.MaxConcurrencyPerKey > 0 {
					// Failure-driven unbind: free the session slot immediately.
					releaseAIKeySessionSlot(redisClient, cluster.Name, key.Name, slotSessionID,
						policy.SessionAffinityRedisPrefix, policy.SessionAffinityTTL, p.proxyState)
				}
				log.Logger.Info("aiClusterInvoke: batch resource 404 on key [name=%s], batch bindings cleared", key.Name)
				return res, action, cluster, nil, newBodyModel
			}
			// other 4xx client errors (e.g. 400): stop key-level retry
			return res, action, cluster, nil, newBodyModel
		}
	}

	return res, action, cluster, lastErr, newBodyModel
}

// aiFallbackStatusCodes defines the 4xx status codes that should trigger
// cluster-level fallback by default. 5xx is handled uniformly by code >= 500.
// This matches DeepSeek issue #1317 requirements (400/401/402/422/429) and
// aligns with Bifrost's built-in status code classification.
var aiFallbackStatusCodes = map[int]struct{}{
	400: {},
	401: {},
	402: {},
	403: {},
	422: {},
	429: {},
}

// aiGatewayFailureResponse builds the unified AiError response for a
// gateway-side failure with a live client (issue #1441). A request that the
// balance layer rejected with ErrBkNoBackend keeps the BK_NO_BACKEND business
// contract (HTTP 500, providers.md "effective pool" clause, issue #1453):
// an empty instance pool is capacity exhaustion, not a backend fault, and
// clients/alerts must be able to tell them apart. Every other failure keeps
// the BACKEND_UNAVAILABLE / 502 contract.
//
// AiError.CreateErrorResponse marks the response as gateway-generated
// (X-Bfe-Gw-Error), so normalizeUpstreamError skips it. The messages are
// generic on purpose - internal topology (host/port) must not leak to
// clients; the detail stays in bfe.log and in err_code/err_msg.
//
// issue #1482: an EPP admission refusal keeps the status the EPP decided
// (429 EPP_OVERLOAD / 503 EPP_NO_CAPACITY) and forwards its Retry-After hint;
// the EPP body is never echoed because it may carry pool topology.
func aiGatewayFailureResponse(basicReq *bfe_basic.Request) *bfe_http.Response {
	if basicReq.ErrCode == bfe_basic.ErrBkNoBackend {
		return bfe_basic.NewAiError(bfe_basic.CodeNoBackend, bfe_basic.TypeInternalError,
			"no available backend for this request").CreateErrorResponse(basicReq)
	}
	if basicReq.ErrCode == bfe_basic.ErrBkBodyProcess {
		// Request-phase body-process rejection (content audit REJECT,
		// SC35 TC-02): a policy rejection rather than a backend fault, so
		// it keeps the HTTP 500 business contract with a dedicated code
		// (same treatment shape as BK_NO_BACKEND above).
		return bfe_basic.NewAiError(bfe_basic.CodeContentRejected, bfe_basic.TypeInvalidRequestError,
			"request rejected by content audit").CreateErrorResponse(basicReq)
	}
	if basicReq.ErrCode == bfe_basic.ErrEppRejected {
		code, errType, msg := bfe_basic.CodeEppOverload, bfe_basic.TypeRateLimitError,
			"gateway capacity exhausted, retry later"
		rej := bal_gslb.EPPRejectedDetail(basicReq)
		if rej != nil && rej.StatusCode == bfe_http.StatusServiceUnavailable {
			code, errType, msg = bfe_basic.CodeEppNoCapacity, bfe_basic.TypeInternalError,
				"gateway has no capacity for this request"
		}
		res := bfe_basic.NewAiError(code, errType, msg).CreateErrorResponse(basicReq)
		if rej != nil && rej.RetryAfter != "" {
			res.Header.Set("Retry-After", rej.RetryAfter)
		}
		return res
	}
	return bfe_basic.NewAiError(bfe_basic.CodeBackendUnavailable, bfe_basic.TypeInternalError,
		"upstream backend unavailable for this request").CreateErrorResponse(basicReq)
}

// isAIClientAbort reports whether the request failed because the client went
// away or the response could not be written (issue #1441). For such requests
// a synthetic body cannot be delivered, so the legacy bare-500 record is
// kept instead of the unified AiError body.
func isAIClientAbort(errCode error) bool {
	switch errCode {
	case bfe_basic.ErrClientWrite, bfe_basic.ErrClientClose, bfe_basic.ErrClientReset:
		return true
	}
	return false
}

func shouldTriggerFallback(res *bfe_http.Response, err error, authStyle string) bool {
	if err != nil {
		return true
	}
	if res == nil {
		// Issue #1440 (step 3): (nil, nil) is not a decidable result; treat
		// it as fallback-eligible as a hard invariant. aiClusterInvoke no
		// longer returns this shape after the synthetic-429 change, so this
		// branch is defense-in-depth for any future call path. The
		// ErrAiRateLimit short-circuit in ServeHTTPForAI runs before this
		// function and keeps its local-RL semantics.
		return true
	}
	code := getResponseStatus(res)

	// Protocol-specific error normalization seam: pick the normalizer of
	// the adapter identified for this request (unknown styles fall back to
	// the openai adapter). Phase 1: every adapter returns the default
	// normalizer, which always returns nil, so the legacy status-code
	// whitelist below keeps deciding, unchanged.
	if perr := modelprotocol.Get(authStyle).ErrorNormalizer().Normalize(code, nil, nil); perr != nil {
		return perr.IsUpstream && (perr.SwapKey || perr.Retryable)
	}

	if code >= 500 {
		return true
	}
	if _, ok := aiFallbackStatusCodes[code]; ok {
		return true
	}
	return false
}

func getResponseStatus(res *bfe_http.Response) int {
	if res == nil {
		return 0
	}
	return res.StatusCode
}

func (p *ReverseProxy) resetRequestForRetry(basicReq *bfe_basic.Request) bool {
	// desc backend connection counter
	if basicReq.Trans.Backend != nil {
		basicReq.Trans.Backend.DecConnNum()
		basicReq.Trans.Backend = nil
	}
	basicReq.Trans.Transport = nil
	basicReq.RetryTime = 0

	// reset out request so body can be re-read
	basicReq.OutRequest = nil

	// rewind request body for next fallback attempt
	if !rewindRequestBody(basicReq.HttpRequest) {
		return false
	}

	// clear error info from previous attempt
	basicReq.ErrCode = nil
	basicReq.ErrMsg = ""
	return true
}

// shouldRewriteBodyModel reports whether the resolved target model may be
// written into the request body on this attempt (issue #1426). The rewrite is
// skipped for provider-native batch/file passthrough traffic, whose body
// (multipart upload, batch create JSON) must reach the backend byte-for-byte,
// and for any request whose Content-Type explicitly says the body is not
// JSON (defense in depth for future passthrough-like modes).
func shouldRewriteBodyModel(aiMeta *bfe_basic.AiBasicInfo, h bfe_http.Header, targetModel, bodyModel string) bool {
	if targetModel == "" || targetModel == bodyModel {
		return false
	}
	if isBatchPassthroughMode(aiMeta) {
		return false
	}
	if isNonJsonContentType(h) {
		return false
	}
	return true
}

// isNonJsonContentType reports whether the request Content-Type explicitly
// declares a non-JSON body. A missing or malformed header is treated as
// JSON-allowed: some clients send a JSON body without a Content-Type and the
// model rewrite must keep working for them.
func isNonJsonContentType(h bfe_http.Header) bool {
	ct := h.Get("Content-Type")
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "application/json" || strings.HasSuffix(mediaType, "+json") {
		return false
	}
	return true
}

// isBatchPassthroughMode reports whether the request is a files/batches
// (OpenAI Batch API) operation. Batch traffic streams potentially large
// file bodies that must never be buffered for retry: the proxy forwards it
// exactly once, without cluster fallback or key-level retry, and without
// rewriting the request body (shouldRewriteBodyModel). Upload counting
// and download usage parsing are handled by mod_ai_batch on the stream.
func isBatchPassthroughMode(aiMeta *bfe_basic.AiBasicInfo) bool {
	return aiMeta != nil &&
		(aiMeta.Mode == bfe_basic.ModeFile || aiMeta.Mode == bfe_basic.ModeBatch)
}

// prepareRequestBodyForRetry makes the request body rewindable for fallback.
// If the body already implements Rewindable, it returns true directly.
// Otherwise, it tries to convert the body to bytes_body via GetBodyAccessor.
// It rejects wrapping when the total bytes_body buffer size reaches the limit.
func prepareRequestBodyForRetry(req *bfe_http.Request) bool {
	// if total buffer size already reaches the limit, do not wrap (no retry)
	if limit := bfe_http.TotalBodyBufferSizeLimit(); limit > 0 {
		if bfe_http.TotalBytesBodyBuffer() >= limit {
			return false
		}
	}
	if req.Body == nil {
		return true
	}
	if _, ok := req.Body.(bfe_http.Rewindable); ok {
		return true
	}
	if _, err := req.GetBodyAccessor(); err != nil {
		return false
	}
	_, ok := req.Body.(bfe_http.Rewindable)
	return ok
}

// rewindRequestBody rewinds the request body to the beginning.
// It assumes the body already implements Rewindable.
func rewindRequestBody(req *bfe_http.Request) bool {
	if req.Body == nil {
		return true
	}
	rewindable, ok := req.Body.(bfe_http.Rewindable)
	if !ok {
		return false
	}
	return rewindable.Rewind()
}

// aiKeyAttemptState tracks key usage within one aiClusterInvoke call.
type aiKeyAttemptState struct {
	usedSet map[int]struct{} // index of keys used for 429 in this request
	deadSet map[int]struct{} // index of keys dead for 401/402/403 in this request
}

func newAIKeyAttemptState() *aiKeyAttemptState {
	return &aiKeyAttemptState{
		usedSet: make(map[int]struct{}),
		deadSet: make(map[int]struct{}),
	}
}

// selectAIKey selects one key by weighted random.
// keys should have weight > 0 and total weight > 0.
func selectAIKey(keys []cluster_conf.AIKey) (cluster_conf.AIKey, int) {
	if len(keys) == 1 {
		return keys[0], 0
	}

	total := 0
	for _, k := range keys {
		total += k.Weight
	}
	if total <= 0 {
		return cluster_conf.AIKey{}, -1
	}

	r := rand.Intn(total)
	sum := 0
	for i, k := range keys {
		sum += k.Weight
		if r < sum {
			return k, i
		}
	}
	return keys[len(keys)-1], len(keys) - 1
}

// chooseNextAIKey returns next eligible key and its index.
// If all keys are dead, returns (-1, empty key, false).
// If all alive keys are in used_set, clears used_set and retries.
// chooseNextAIKey selects a key among allowed (indices into keys; nil means
// every index). The returned index is always an index into keys, which is the
// space aiKeyAttemptState.deadSet / usedSet is keyed by.
func chooseNextAIKey(keys []cluster_conf.AIKey, allowed []int, state *aiKeyAttemptState) (int, cluster_conf.AIKey, bool) {
	ordered := allowed
	if ordered == nil {
		ordered = make([]int, len(keys))
		for i := range keys {
			ordered[i] = i
		}
	}

	var eligible []cluster_conf.AIKey
	var indices []int

	for _, i := range ordered {
		if i < 0 || i >= len(keys) {
			continue
		}
		k := keys[i]
		if k.Weight == 0 {
			continue
		}
		if _, dead := state.deadSet[i]; dead {
			continue
		}
		eligible = append(eligible, k)
		indices = append(indices, i)
	}

	if len(eligible) == 0 {
		return -1, cluster_conf.AIKey{}, false
	}

	// filter out used_set keys
	var filteredKeys []cluster_conf.AIKey
	var filteredIdx []int
	for j, k := range eligible {
		idx := indices[j]
		if _, used := state.usedSet[idx]; used {
			continue
		}
		filteredKeys = append(filteredKeys, k)
		filteredIdx = append(filteredIdx, idx)
	}

	if len(filteredKeys) == 0 {
		// all alive keys used (429 only), reset used_set and try again
		state.usedSet = make(map[int]struct{})
		filteredKeys = eligible
		filteredIdx = indices
	}

	_, selectedIdx := selectAIKey(filteredKeys)
	if selectedIdx < 0 {
		return -1, cluster_conf.AIKey{}, false
	}
	return filteredIdx[selectedIdx], filteredKeys[selectedIdx], true
}

// calcBackoff calculates exponential backoff with jitter.
func calcBackoff(initial, max, attempt int) time.Duration {
	backoff := initial
	for i := 1; i < attempt; i++ {
		backoff *= 2
		if backoff > max {
			backoff = max
			break
		}
	}
	// add jitter (±20%)
	jitter := backoff / 5
	if jitter > 0 {
		backoff = backoff - jitter/2 + rand.Intn(jitter)
	}
	return time.Duration(backoff) * time.Millisecond
}

// defaultAIKeyPolicy returns the default key policy.
func defaultAIKeyPolicy() cluster_conf.AIKeyPolicy {
	return cluster_conf.AIKeyPolicy{
		Strategy:                     "weighted_random",
		MaxRetries:                   0,
		RetryBackoffInitial:          500,
		RetryBackoffMax:              5000,
		SessionAffinity:              false,
		SessionAffinityTTL:           600,
		SessionAffinityRedisPrefix:   "bfe:ai:key_affinity",
		SessionAffinityPenaltyEnable: true,

		// Must stay identical to aiKeyPenaltyDefaultTTL* in cluster_conf and to
		// the control-plane defaults.
		SessionAffinityPenaltyTTL429:  60,
		SessionAffinityPenaltyTTLAuth: 300,
	}
}

// clientKeySessionID returns the session identifier for API-Key affinity.
// It prefers the stable ClientKeyId; if absent, falls back to a hash of the
// raw API-Key value.
func clientKeySessionID(basicReq *bfe_basic.Request) string {
	if ai := basicReq.GetAiBasicInfo(); ai != nil && ai.ClientKeyId != "" {
		return ai.ClientKeyId
	}
	key := bfe_basic.GetApiKey(basicReq)
	if key == "" {
		return ""
	}
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

// batchAffinityTTLSec is the TTL of batch-level key affinity bindings
// (bfe_basic.BatchAffinityKey). It covers the 24h provider completion window
// plus a 24h download grace; bindings refresh sliding on every hit. Fixed
// value by design: batch bindings are independent of the (configurable)
// client-session affinity prefix/TTL.
const batchAffinityTTLSec = 172800

// redisGetBatchBinding resolves the bound upstream key for a batch/file
// operation from the batch affinity namespace (written by mod_ai_batch).
// BatchId is preferred over FileId. Returns "" on miss/error (fail-open).
func redisGetBatchBinding(clusterName string, hint *bfe_basic.AiBatchRouteHint,
	client redis_client.Client, proxyState *ProxyState) string {
	if hint == nil || client == nil {
		return ""
	}
	for _, id := range []string{hint.BatchId, hint.FileId} {
		if id == "" {
			continue
		}
		key := bfe_basic.BatchAffinityKey(clusterName, id)
		b, found, err := redisGetOrMiss(client, key)
		if err != nil {
			log.Logger.Warn("aiKeyAffinity: batch binding get error[%v]", err)
			if proxyState != nil {
				proxyState.ReqAiKeyAffinityRedisErr.Inc(1)
			}
			continue
		}
		if !found || len(b) == 0 {
			continue
		}
		// sliding renewal on hit
		if err := client.Expire(key, batchAffinityTTLSec); err != nil {
			log.Logger.Warn("aiKeyAffinity: batch binding refresh error[%v]", err)
			if proxyState != nil {
				proxyState.ReqAiKeyAffinityRedisErr.Inc(1)
			}
		}
		return string(b)
	}
	return ""
}

// redisDeleteBatchBindings removes the batch/file bindings of the current
// operation; used when the upstream answers 404 (resource lives on another
// key for channel-type providers).
func redisDeleteBatchBindings(clusterName string, hint *bfe_basic.AiBatchRouteHint, client redis_client.Client) {
	if hint == nil || client == nil {
		return
	}
	for _, id := range []string{hint.BatchId, hint.FileId} {
		if id == "" {
			continue
		}
		if err := client.Delete(bfe_basic.BatchAffinityKey(clusterName, id)); err != nil {
			log.Logger.Warn("aiKeyAffinity: batch binding delete error[%v]", err)
		}
	}
}

// aiKeyAffinityRedisKey returns the Redis key for session->key binding.
func aiKeyAffinityRedisKey(clusterName, sessionID, prefix string) string {
	return fmt.Sprintf("%s:%s:%s", prefix, clusterName, sessionID)
}

// aiKeyAffinityPenaltyRedisKey returns the Redis key for key penalty.
func aiKeyAffinityPenaltyRedisKey(clusterName, keyName, prefix string) string {
	return fmt.Sprintf("%s:penalty:%s:%s", prefix, clusterName, keyName)
}

// redisGetOrMiss reads key and normalizes an absent key to a miss instead of
// an error: RedisClient.Get reports a missing key as redis.ErrNil so that
// callers can tell "not bound yet" (normal control flow for affinity) from a
// real Redis failure (issue #1472). The (nil, nil) form is still handled for
// clients that report a miss as an empty value.
func redisGetOrMiss(client redis_client.Client, key string) ([]byte, bool, error) {
	val, err := client.Get(key)
	if err != nil {
		if redis_client.IsKeyNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if val == nil {
		return nil, false, nil
	}
	b, ok := val.([]byte)
	if !ok {
		return nil, false, fmt.Errorf("unexpected redis value type %T", val)
	}
	return b, true, nil
}

func redisGetBinding(clusterName, sessionID string, policy cluster_conf.AIKeyPolicy, client redis_client.Client) (string, error) {
	key := aiKeyAffinityRedisKey(clusterName, sessionID, policy.SessionAffinityRedisPrefix)
	b, found, err := redisGetOrMiss(client, key)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return string(b), nil
}

func redisSetBinding(clusterName, sessionID, keyName string, policy cluster_conf.AIKeyPolicy, client redis_client.Client) error {
	key := aiKeyAffinityRedisKey(clusterName, sessionID, policy.SessionAffinityRedisPrefix)
	return client.Setex(key, []byte(keyName), policy.SessionAffinityTTL)
}

func redisDeleteBinding(clusterName, sessionID string, policy cluster_conf.AIKeyPolicy, client redis_client.Client) error {
	key := aiKeyAffinityRedisKey(clusterName, sessionID, policy.SessionAffinityRedisPrefix)
	return client.Delete(key)
}

func isKeyPenalized(clusterName, keyName string, policy cluster_conf.AIKeyPolicy, client redis_client.Client) bool {
	key := aiKeyAffinityPenaltyRedisKey(clusterName, keyName, policy.SessionAffinityRedisPrefix)
	val, err := client.Get(key)
	if err != nil {
		return false
	}
	return val != nil
}

func setKeyPenalty(clusterName, keyName, reason string, ttl int, policy cluster_conf.AIKeyPolicy, client redis_client.Client) {
	if ttl <= 0 {
		// Redis treats expire=0 as "never expire": skipping the write is far
		// safer than turning a transient failure into a permanent penalty.
		// The loader fills defaults, so this only fires for a policy that was
		// built without AIKeyPolicyCheck.
		log.Logger.Warn("aiKeyAffinity: skip penalty for key[%s] reason[%s]: invalid ttl[%d]", keyName, reason, ttl)
		return
	}
	key := aiKeyAffinityPenaltyRedisKey(clusterName, keyName, policy.SessionAffinityRedisPrefix)
	if err := client.Setex(key, []byte(reason), ttl); err != nil {
		log.Logger.Warn("aiKeyAffinity: set penalty error[%v]", err)
	}
}

// filterPenaltyKeys returns the indices (into keys) of the keys that may be
// selected, plus the number of usable keys skipped because of a penalty.
// Indices are kept in the caller's key space on purpose: the attempt state
// (deadSet/usedSet) is keyed by the position in AIConf.Keys, so returning a
// re-indexed sub-slice would make a healthy key look dead (see
// docs/zh_cn/modifications/2026-11-04-ai-key-penalty-filter-index-mismatch/).
func filterPenaltyKeys(clusterName string, keys []cluster_conf.AIKey, policy cluster_conf.AIKeyPolicy, client redis_client.Client) ([]int, int) {
	var allowed []int
	skipped := 0
	for i, k := range keys {
		if k.Weight == 0 {
			// Weight=0 keys are never eligible for selection; they must not
			// count as candidates (issue #1439).
			continue
		}
		if !isKeyPenalized(clusterName, k.Name, policy, client) {
			allowed = append(allowed, i)
		} else {
			skipped++
		}
	}
	if len(allowed) == 0 {
		// All usable keys are penalized (circuit breaker, issue #1439):
		// return no candidates so chooseNextAIKey fails and aiClusterInvoke
		// surfaces a synthetic 429 (issue #1440) for cluster fallback. The
		// old "fallback to original list" branch was removed on purpose:
		// penalized keys must stay excluded until the penalty TTL expires.
		log.Logger.Info("aiKeyAffinity: all usable keys penalized for cluster[%s], circuit break", clusterName)
		return nil, skipped
	}
	return allowed, skipped
}

func findKeyIndexByName(name string, keys []cluster_conf.AIKey) int {
	for i, k := range keys {
		if k.Name == name {
			return i
		}
	}
	return -1
}

func isKeyAlive(idx int, keys []cluster_conf.AIKey, state *aiKeyAttemptState) bool {
	if idx < 0 || idx >= len(keys) {
		return false
	}
	if keys[idx].Weight == 0 {
		return false
	}
	if _, dead := state.deadSet[idx]; dead {
		return false
	}
	return true
}

// chooseAIKeyWithAffinity selects the next eligible AI key, optionally using
// Redis to maintain a session-level binding from ClientKeyId to key name.
// It returns the selected key index, the key, the bound key name (if any),
// and whether a key was successfully selected.
func chooseAIKeyWithAffinity(
	clusterName string,
	keys []cluster_conf.AIKey,
	policy cluster_conf.AIKeyPolicy,
	state *aiKeyAttemptState,
	client redis_client.Client,
	sessionID string,
	proxyState *ProxyState,
	batchHint *bfe_basic.AiBatchRouteHint,
) (int, cluster_conf.AIKey, string, bool) {

	if client == nil || (sessionID == "" && batchHint == nil) ||
		(!policy.SessionAffinity && batchHint == nil) {
		idx, key, ok := chooseNextAIKey(keys, nil, state)
		return idx, key, "", ok
	}

	// short-circuit: single valid key needs no Redis lookup/write.
	// Treat it as already bound so the success path does not rewrite Redis.
	if len(keys) == 1 && keys[0].Weight > 0 {
		return 0, keys[0], keys[0].Name, true
	}

	// allowed is nil when the penalty filter is off (every key is a candidate).
	// An empty non-nil slice means the circuit breaker fired, i.e. no key may be
	// selected; the two must stay distinguishable for chooseNextAIKey.
	var allowed []int
	penaltySkipCount := 0
	if policy.SessionAffinityPenaltyEnable {
		allowed, penaltySkipCount = filterPenaltyKeys(clusterName, keys, policy, client)
		if allowed == nil {
			allowed = []int{}
		}
	}

	// batch-level binding takes precedence: it chains all lifecycle
	// operations (upload -> create -> poll -> download) to one upstream key
	if batchHint != nil {
		if bound := redisGetBatchBinding(clusterName, batchHint, client, proxyState); bound != "" {
			idx := findKeyIndexByName(bound, keys)
			if idx >= 0 && isKeyAlive(idx, keys, state) && !isKeyPenalized(clusterName, bound, policy, client) {
				if proxyState != nil {
					proxyState.ReqAiKeyAffinityHit.Inc(1)
				}
				return idx, keys[idx], bound, true
			}
			// stale batch binding (key dead/penalized): fall through to a
			// fresh selection, the success path will rebind
		}
	}

	if !policy.SessionAffinity || sessionID == "" {
		idx, key, ok := chooseNextAIKey(keys, allowed, state)
		return idx, key, "", ok
	}

	boundName, err := redisGetBinding(clusterName, sessionID, policy, client)
	if err != nil {
		log.Logger.Warn("aiKeyAffinity: redis get binding error[%v], fallback to random", err)
		if proxyState != nil {
			proxyState.ReqAiKeyAffinityRedisErr.Inc(1)
		}
		idx, key, ok := chooseNextAIKey(keys, allowed, state)
		return idx, key, "", ok
	}

	if boundName != "" {
		idx := findKeyIndexByName(boundName, keys)
		if idx >= 0 && isKeyAlive(idx, keys, state) && !isKeyPenalized(clusterName, boundName, policy, client) {
			if proxyState != nil {
				proxyState.ReqAiKeyAffinityHit.Inc(1)
			}
			// Refresh TTL on hit: treat the binding as still in active use.
			if err := client.Expire(aiKeyAffinityRedisKey(clusterName, sessionID, policy.SessionAffinityRedisPrefix), policy.SessionAffinityTTL); err != nil {
				log.Logger.Warn("aiKeyAffinity: refresh ttl error[%v]", err)
				if proxyState != nil {
					proxyState.ReqAiKeyAffinityRedisErr.Inc(1)
				}
			}
			return idx, keys[idx], boundName, true
		}
		// binding stale (key removed/dead/penalized), continue to select a new key
	}

	idx, key, ok := chooseNextAIKey(keys, allowed, state)
	if ok {
		if err := redisSetBinding(clusterName, sessionID, key.Name, policy, client); err != nil {
			log.Logger.Warn("aiKeyAffinity: redis set binding error[%v]", err)
			if proxyState != nil {
				proxyState.ReqAiKeyAffinityRedisErr.Inc(1)
			}
		}
	}
	if proxyState != nil {
		if boundName == "" {
			proxyState.ReqAiKeyAffinityMiss.Inc(1)
		}
		if penaltySkipCount > 0 {
			proxyState.ReqAiKeyAffinityPenaltySkip.Inc(uint(penaltySkipCount))
		}
	}
	return idx, key, boundName, ok
}

// clusterSupportsAuthStyle checks whether the cluster provider supports the
// request protocol/auth style. An empty modelProtocols defaults to OpenAI
// only for backward compatibility.
func clusterSupportsAuthStyle(modelProtocols []string, authStyle string) bool {
	return modelprotocol.Supports(modelProtocols, authStyle)
}
