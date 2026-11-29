package benchmarks

import (
	"bytes"
	"encoding/json"
	"fmt"

	jrpc "github.com/rrb3942/jsonrpc2"
)

const (
	smallRequest = `{"jsonrpc":"2.0","method":"sum","params":[1,2,3],"id":1}`
	messages     = 64
)

var (
	cdrRequest     = request("cdr", cdrParams, 1)
	lrnRequest     = request("lrn", lrnParams, 1)
	httpCDRMax     = largestBatch("cdr", cdrParams, 1_000_000)
	packetCDRMax   = largestBatch("cdr", cdrParams, jrpc.DefaultPacketBufferSize)
	packetCDRBatch = batch("cdr", cdrParams, packetCDRMax)
)

func request(method string, params json.RawMessage, id int) []byte {
	return fmt.Appendf(nil, `{"jsonrpc":"2.0","method":%q,"params":%s,"id":%d}`, method, params, id)
}

func batch(method string, params json.RawMessage, n int) []byte {
	body := []byte{'['}
	for i := range n {
		if i > 0 {
			body = append(body, ',')
		}
		body = append(body, request(method, params, i+1)...)
	}
	return append(body, ']')
}

// largestBatch returns the most requests a batch can hold in under limit bytes.
func largestBatch(method string, params json.RawMessage, limit int) int {
	size := 1 // Opening bracket. Each request also needs a comma or closing bracket.
	for n := 1; ; n++ {
		size += len(request(method, params, n)) + 1
		if size >= limit {
			return n - 1
		}
	}
}

func compactParams(params string) json.RawMessage {
	var out bytes.Buffer
	if err := json.Compact(&out, []byte(params)); err != nil {
		panic(err)
	}
	return out.Bytes()
}

var cdrParams = compactParams(`{
  "ingress_call_id":"ingress-sample-call-0001@edge-a.example",
  "egress_call_id":"egress-sample-call-0001@edge-b.example",
  "ingress_from_tag":"sample-from-01",
  "ingress_to_tag":"sample-to-01",
  "origid":"00000000-0000-4000-8000-000000000001",
  "hostname":"edge-a.example",
  "media_node":"media-a.example",
  "route_attempt":2,
  "disposition":"ANSWERED",
  "ingress_response_code":200,
  "ingress_response_reason":"OK",
  "egress_response_code":200,
  "egress_response_reason":"OK",
  "local_code":200,
  "local_reason":"OK",
  "local_timeout":false,
  "end_cause":"Normal clearing",
  "end_reason_header":"Q.850;cause=16;text=\"Normal clearing\"",
  "end_reason_from_peer":true,
  "disconnector":"egress",
  "reject_stage":"",
  "block_location":"",
  "block_reason":"",
  "ingress_invite":"2025-01-01T00:00:00.012Z",
  "egress_invite":"2025-01-01T00:00:00.021Z",
  "ingress_progress":"2025-01-01T00:00:01.122Z",
  "egress_progress":"2025-01-01T00:00:01.113Z",
  "ingress_final":"2025-01-01T00:00:03.145Z",
  "egress_final":"2025-01-01T00:00:03.140Z",
  "local_final":"2025-01-01T00:00:03.144Z",
  "ingress_cancel":null,
  "ingress_end":"2025-01-01T00:01:15.162Z",
  "egress_end":"2025-01-01T00:01:15.150Z",
  "ingress_duration":"00:01:12.017",
  "egress_duration":"00:01:12.010",
  "ingress_trunk":101,
  "ingress_trunk_prefix":"test-in",
  "ingress_plan":"standard-example-plan",
  "ingress_rate":0.0025,
  "ingress_bill_min_dur":"00:00:06",
  "ingress_bill_interval":"00:00:06",
  "egress_trunk":201,
  "egress_trunk_prefix":"test-out",
  "egress_lcr":"example-route",
  "egress_hunt":2,
  "egress_rate":0.0021,
  "egress_bill_min_dur":"00:00:06",
  "egress_bill_interval":"00:00:06",
  "ingress_dialed":"2025550101",
  "dialed":"2025550101",
  "egress_dialed":"2025550101",
  "ingress_ani":"2025550102",
  "ani":"2025550102",
  "display_ani":"2025550102",
  "egress_ani":"2025550102",
  "ani_registration":"registered",
  "routing_number":"2025550103",
  "ani_state":"DC",
  "ani_country":"US",
  "ani_lata":"236",
  "ani_ocn":"TEST",
  "ani_type":"wireline",
  "routing_state":"DC",
  "routing_country":"US",
  "routing_lata":"236",
  "routing_ocn":"DEMO",
  "routing_type":"wireline",
  "jurisdiction":"intrastate",
  "ingress_remote":"192.0.2.10:5060",
  "ingress_local":"192.0.2.11:5060",
  "ingress_transport":"udp",
  "egress_remote":"198.51.100.10:5061",
  "egress_local":"198.51.100.11:5061",
  "egress_host":"gateway.example",
  "egress_transport":"tls",
  "ingress_media":"192.0.2.20:10000",
  "ingress_media_learned":"192.0.2.20:10000",
  "ingress_media_country":"US",
  "ingress_rtp_in":3550,
  "ingress_rtp_trans":"RTP/AVP",
  "ingress_codecs":["PCMU","telephone-event"],
  "ingress_mos_avg":4.25,
  "egress_media":"198.51.100.20:10002",
  "egress_media_learned":"198.51.100.20:10002",
  "egress_media_country":"US",
  "egress_rtp_in":3548,
  "egress_rtp_trans":"RTP/AVP",
  "egress_codecs":["PCMU","telephone-event"],
  "egress_mos_avg":4.19,
  "fax_initiator":null,
  "attest":"A",
  "x5u":"https://certs.example/example.pem",
  "spc":"DEMO",
  "verstat":"verified",
  "stir_chain":["sample-ingress","sample-egress"],
  "stir_chain_details":{"entries":[{"role":"origin","attestation":"A","claims":{"origid":"sample-01"}},{"role":"forwarder","attestation":"B","claims":{"origid":"sample-02"}}]},
  "fas_score":12,
  "fas_reasons":["early-media"],
  "spam_score":8,
  "spam_reasons":["example-category"],
  "fraud_score":5,
  "violation_score":0,
  "route_trace":[{"attempt":1,"route":{"name":"primary-example","trunk":200},"outcomes":["unavailable","retry"]},{"attempt":2,"route":{"name":"backup-example","trunk":201},"outcomes":["answered"]}]
}`)

var lrnParams = compactParams(`{
  "received_at":"2025-01-01T00:00:00.012Z",
  "completed_at":"2025-01-01T00:00:00.025Z",
  "source_ip":"192.0.2.31",
  "resolver_ip":"198.51.100.42",
  "dialed":"2025550104",
  "routing_number":"2025550105",
  "request_id":"example-lrn-01",
  "carrier":"example-carrier",
  "state":"DC",
  "country":"US",
  "ocn":"DEMO",
  "source":"cache",
  "status":200,
  "attempts":1,
  "duration_ms":13,
  "ported":true
}`)
