package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClusterOverviewPopulatesDocsSizeShardsAndAllocation(t *testing.T) {
	state := json.RawMessage(`{
		"cluster_manager_node": "node1",
		"routing_table": {"indices": {"idx": {"shards": {
			"0": [
				{"index":"idx","shard":0,"primary":true,"state":"STARTED","node":"node1","relocating_node":null},
				{"index":"idx","shard":0,"primary":false,"state":"STARTED","node":"node2","relocating_node":"node3"}
			]
		}}}},
		"blocks": {"indices": {}}
	}`)
	idxStats := json.RawMessage(`{
		"_all": {"primaries":{"docs":{"count":10}},"total":{"store":{"size_in_bytes":200}}},
		"indices": {"idx": {
			"primaries":{"docs":{"count":10,"deleted":2},"store":{"size_in_bytes":100}},
			"total":{"store":{"size_in_bytes":200}}
		}}
	}`)
	settings := json.RawMessage(`{"persistent":{},"transient":{}}`)
	aliases := json.RawMessage(`{"idx":{"aliases":{"a1":{}}}}`)
	health := json.RawMessage(`{"cluster_name":"c1","status":"green","number_of_nodes":3,"active_shards":2,"unassigned_shards":0}`)
	nodesInfo := json.RawMessage(`{"nodes":{"node1":{"version":"9.4.3","attributes":{"zone":"a","ml.machine_memory":"1","xpack.installed":"true"},"os":{"available_processors":4},"jvm":{"version":"21"}}}}`)
	nodesStats := json.RawMessage(`{"nodes":{"node1":{"name":"n1","host":"h1","ip":"1.1.1.1","roles":["cluster_manager","data"],"os":{"cpu":{"percent":12,"load_average":{"1m":0.5}}},"jvm":{"mem":{"heap_used_in_bytes":10,"heap_max_in_bytes":100,"heap_used_percent":10}},"fs":{"total":{"total_in_bytes":100,"free_in_bytes":40}}}}}`)

	body, err := ClusterOverview(state, nodesStats, idxStats, settings, aliases, health, nodesInfo, nil, nil)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}

	var out struct {
		DocsCount       int64            `json:"docs_count"`
		SizeInBytes     int64            `json:"size_in_bytes"`
		ShardAllocation bool             `json:"shard_allocation"`
		Indices         []OverviewIndex  `json:"indices"`
		Nodes           []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.DocsCount != 10 || out.SizeInBytes != 200 {
		t.Errorf("docs/size = %d/%d, want 10/200", out.DocsCount, out.SizeInBytes)
	}
	if !out.ShardAllocation {
		t.Error("shard_allocation = false, want true when unset (default all)")
	}
	if len(out.Indices) != 1 {
		t.Fatalf("indices = %d, want 1", len(out.Indices))
	}
	idx := out.Indices[0]
	if idx.DocCount != 10 || idx.DeletedDocs != 2 || idx.SizeInBytes != 100 || idx.TotalSizeInBytes != 200 {
		t.Errorf("index stats = %+v, want docs 10 deleted 2 size 100 total 200", idx)
	}
	if idx.NumShards != 1 || idx.NumReplicas != 1 {
		t.Errorf("shards/replicas = %d/%d, want 1/1", idx.NumShards, idx.NumReplicas)
	}
	if len(idx.Shards["node1"]) != 1 || len(idx.Shards["node2"]) != 1 {
		t.Errorf("shard grouping = %+v, want node1 and node2", idx.Shards)
	}
	if len(idx.Shards["node3"]) != 1 || idx.Shards["node3"][0].State != "INITIALIZING" {
		t.Errorf("relocating synthetic shard missing: %+v", idx.Shards["node3"])
	}
	if len(idx.Aliases) != 1 || idx.Aliases[0] != "a1" {
		t.Errorf("aliases = %v, want [a1]", idx.Aliases)
	}
	if len(out.Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(out.Nodes))
	}
	node := out.Nodes[0]
	if node["master"] != true || node["current_master"] != true {
		t.Errorf("cluster_manager role not resolved: %+v", node)
	}
	attrs := node["attributes"].(map[string]any)
	if _, ok := attrs["zone"]; !ok {
		t.Errorf("custom attribute zone missing: %+v", attrs)
	}
	if _, ok := attrs["ml.machine_memory"]; ok {
		t.Errorf("internal attribute not stripped: %+v", attrs)
	}
}

func TestClusterOverviewClosedIndexAndEmptySlices(t *testing.T) {
	state := json.RawMessage(`{"master_node":"n1","routing_table":{"indices":{}},"blocks":{"indices":{"closed-idx":{"4":{"read_only":true}}}}}`)
	idxStats := json.RawMessage(`{"_all":{"primaries":{"docs":{"count":0}},"total":{"store":{"size_in_bytes":0}}},"indices":{}}`)
	body, err := ClusterOverview(state, json.RawMessage(`{}`), idxStats, json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), nil, nil)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}
	var out struct {
		Indices []OverviewIndex  `json:"indices"`
		Nodes   []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Indices == nil || out.Nodes == nil {
		t.Fatal("indices/nodes must be non-nil empty slices")
	}
	if len(out.Indices) != 1 || !out.Indices[0].Closed {
		t.Errorf("closed index not reported: %+v", out.Indices)
	}
}

func TestClusterOverviewClosedDataStreamBackingIndexKeepsUnhealthyShards(t *testing.T) {
	state := json.RawMessage(`{
		"cluster_manager_node": "n1",
		"routing_table": {"indices": {
			".ds-logs-test-2026.12.09-000001": {"shards": {
				"0": [
					{"index":".ds-logs-test-2026.12.09-000001","shard":0,"primary":true,"state":"STARTED","node":"n1","relocating_node":null},
					{"index":".ds-logs-test-2026.12.09-000001","shard":0,"primary":false,"state":"UNASSIGNED","node":null,"relocating_node":null,"unassigned_info":{"reason":"INDEX_CLOSED","at":"2026-12-09T08:18:25.682Z","allocation_status":"no_attempt"}}
				]
			}}
		}},
		"blocks": {"indices": {
			".ds-logs-test-2026.12.09-000001": {"4": {"description": "index closed", "retryable": false, "levels": ["read", "write"]}}
		}}
	}`)
	dataStreams := json.RawMessage(`{"data_streams":[{"name":"logs-test","status":"YELLOW","generation":1,"indices":[{"index_name":".ds-logs-test-2026.12.09-000001"}]}]}`)
	body, err := ClusterOverview(state, json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), dataStreams, nil)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}
	var out struct {
		Indices []OverviewIndex `json:"indices"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Indices) != 1 {
		t.Fatalf("indices = %d, want 1", len(out.Indices))
	}
	idx := out.Indices[0]
	if !idx.Closed || idx.Status != "closed" {
		t.Errorf("index = %+v, want closed status", idx)
	}
	if !idx.BackingIndex || idx.DataStream != "logs-test" {
		t.Errorf("index = %+v, want data stream backing index", idx)
	}
	if !idx.Unhealthy || idx.UnassignedShardCount != 1 {
		t.Errorf("index = %+v, want unhealthy with 1 unassigned shard", idx)
	}
	if shards := idx.Shards["unassigned"]; len(shards) != 1 || shards[0].UnassignedInfo == nil || shards[0].UnassignedInfo.Reason != "INDEX_CLOSED" {
		t.Errorf("unassigned shard info = %+v, want INDEX_CLOSED", shards)
	}
}

func TestClusterOverviewTransientAllocationWins(t *testing.T) {
	state := json.RawMessage(`{"master_node":"n1","routing_table":{"indices":{}},"blocks":{}}`)
	settings := json.RawMessage(`{"persistent":{"cluster":{"routing":{"allocation":{"enable":"all"}}}},"transient":{"cluster":{"routing":{"allocation":{"enable":"none"}}}}}`)
	body, err := ClusterOverview(state, json.RawMessage(`{}`), json.RawMessage(`{}`), settings, json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), nil, nil)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}
	var out struct {
		ShardAllocation bool `json:"shard_allocation"`
	}
	_ = json.Unmarshal(body, &out)
	if out.ShardAllocation {
		t.Error("shard_allocation = true, want false when transient disables allocation")
	}
}

func TestClusterOverviewIndexHealthAndUnreplicated(t *testing.T) {
	state := json.RawMessage(`{
		"cluster_manager_node": "n1",
		"routing_table": {"indices": {
			"yellow-idx": {"shards": {
				"0": [
					{"index":"yellow-idx","shard":0,"primary":true,"state":"STARTED","node":"n1"},
					{"index":"yellow-idx","shard":0,"primary":false,"state":"UNASSIGNED","node":null,"unassigned_info":{"reason":"NO_REPLICA","at":"2024-01-01T00:00:00Z","details":"only one node","last_allocation_status":"no"}}
				]
			}},
			"red-idx": {"shards": {
				"0": [
					{"index":"red-idx","shard":0,"primary":true,"state":"UNASSIGNED","node":null,"unassigned_info":{"reason":"INDEX_CREATED"}}
				]
			}},
			"single-idx": {"shards": {
				"0": [
					{"index":"single-idx","shard":0,"primary":true,"state":"STARTED","node":"n1"}
				]
			}}
		}},
		"blocks": {"indices": {}}
	}`)
	body, err := ClusterOverview(state, json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), nil, nil)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}
	var out struct {
		Indices []OverviewIndex `json:"indices"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	byName := map[string]OverviewIndex{}
	for _, idx := range out.Indices {
		byName[idx.Name] = idx
	}
	yellow := byName["yellow-idx"]
	if yellow.Status != "yellow" || !yellow.Unhealthy || yellow.UnassignedShardCount != 1 {
		t.Errorf("yellow index = %+v, want yellow with 1 unassigned", yellow)
	}
	unassigned := yellow.Shards["unassigned"]
	if len(unassigned) != 1 || unassigned[0].UnassignedInfo == nil || unassigned[0].UnassignedInfo.Reason != "NO_REPLICA" {
		t.Errorf("unassigned shard info = %+v, want NO_REPLICA", unassigned)
	}
	red := byName["red-idx"]
	if red.Status != "red" || !red.Unhealthy {
		t.Errorf("red index = %+v, want red", red)
	}
	single := byName["single-idx"]
	if single.Status != "green" || !single.Unreplicated {
		t.Errorf("single index = %+v, want green and unreplicated", single)
	}
}

func TestClusterOverviewRelocatingPrimaryIsYellowNotRed(t *testing.T) {
	state := json.RawMessage(`{
		"cluster_manager_node": "n1",
		"routing_table": {"indices": {
			"relocating-idx": {"shards": {
				"0": [
					{"index":"relocating-idx","shard":0,"primary":true,"state":"RELOCATING","node":"n1","relocating_node":"n2"}
				]
			}}
		}},
		"blocks": {"indices": {}}
	}`)
	body, err := ClusterOverview(state, json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), nil, nil)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}
	var out struct {
		Indices []OverviewIndex `json:"indices"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Indices) != 1 {
		t.Fatalf("indices = %d, want 1", len(out.Indices))
	}
	idx := out.Indices[0]
	if idx.Status != "yellow" {
		t.Errorf("relocating primary status = %q, want yellow (primary still active on source node)", idx.Status)
	}
	if !idx.Unhealthy || idx.RelocatingShardCount != 1 {
		t.Errorf("relocating index = %+v, want unhealthy with 1 relocating shard", idx)
	}
}

func TestClusterOverviewDataStreamBackingIndex(t *testing.T) {
	state := json.RawMessage(`{
		"cluster_manager_node": "n1",
		"routing_table": {"indices": {
			".ds-logs-app-000001": {"shards": {
				"0": [{"index":".ds-logs-app-000001","shard":0,"primary":true,"state":"STARTED","node":"n1"}]
			}}
		}},
		"blocks": {"indices": {}}
	}`)
	idxStats := json.RawMessage(`{"indices":{".ds-logs-app-000001":{"primaries":{"docs":{"count":7},"store":{"size_in_bytes":100}},"total":{"store":{"size_in_bytes":100}}}}}`)
	dataStreams := json.RawMessage(`{"data_streams":[{"name":"logs-app","timestamp_field":{"name":"@timestamp"},"indices":[{"index_name":".ds-logs-app-000001"}],"generation":1,"status":"GREEN","template":"logs-app-template"}]}`)
	body, err := ClusterOverview(state, json.RawMessage(`{}`), idxStats, json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), dataStreams, nil)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}
	var out struct {
		Indices     []OverviewIndex     `json:"indices"`
		DataStreams []DataStreamSummary `json:"data_streams"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Indices) != 1 {
		t.Fatalf("indices = %d, want 1", len(out.Indices))
	}
	idx := out.Indices[0]
	if idx.Special || !idx.BackingIndex || idx.DataStream != "logs-app" || !idx.IsWriteIndex {
		t.Errorf("backing index = %+v, want non-special backing index of logs-app (write)", idx)
	}
	if len(out.DataStreams) != 1 || out.DataStreams[0].DocCount != 7 || out.DataStreams[0].SizeInBytes != 100 {
		t.Errorf("data streams = %+v, want aggregated docs/size", out.DataStreams)
	}
}

type overviewCPUFields struct {
	CPUPercent         *float64 `json:"cpu_percent"`
	CPUSource          string   `json:"cpu_source"`
	ResourceCPUPercent *float64 `json:"resource_cpu_percent"`
	OSCPUPercent       *int     `json:"os_cpu_percent"`
	ProcessCPUPercent  *int     `json:"process_cpu_percent"`
}

func overviewCPUNodeFields(t *testing.T, body json.RawMessage) map[string]overviewCPUFields {
	t.Helper()
	var out struct {
		Nodes []struct {
			Name string `json:"name"`
			overviewCPUFields
		} `json:"nodes"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal overview nodes: %v", err)
	}
	result := make(map[string]overviewCPUFields, len(out.Nodes))
	for _, node := range out.Nodes {
		result[node.Name] = node.overviewCPUFields
	}
	return result
}

func TestClusterOverviewNodeCPUSources(t *testing.T) {
	state := json.RawMessage(`{"cluster_manager_node":"n1","routing_table":{"indices":{}},"blocks":{"indices":{}}}`)
	nodesInfo := json.RawMessage(`{"nodes":{
		"n1":{"version":"3.4.0","os":{"available_processors":4},"jvm":{"version":"21"}},
		"n2":{"version":"3.4.0","os":{"available_processors":4},"jvm":{"version":"21"}},
		"n3":{"version":"3.4.0","os":{"available_processors":4},"jvm":{"version":"21"}}
	}}`)
	nodesStats := json.RawMessage(`{"nodes":{
		"n1":{"name":"node-1","roles":["data"],"os":{"cpu":{"percent":-1}},"process":{"cpu":{"percent":-1}},"jvm":{"mem":{}},"fs":{"total":{"total_in_bytes":0}}},
		"n2":{"name":"node-2","roles":["data"],"os":{"cpu":{"percent":-1}},"process":{"cpu":{"percent":11}},"jvm":{"mem":{}},"fs":{"total":{"total_in_bytes":0}}},
		"n3":{"name":"node-3","roles":["data"],"os":{"cpu":{"percent":25}},"process":{"cpu":{"percent":9}},"jvm":{"mem":{}},"fs":{"total":{"total_in_bytes":0}}}
	}}`)
	resourceStats := json.RawMessage(`{"nodes":{
		"n1":{"resource_usage_stats":{"cpu_utilization_percent":12.34}},
		"n2":{"resource_usage_stats":{}},
		"n3":{"resource_usage_stats":{"cpu_utilization_percent":-1}}
	}}`)

	body, err := ClusterOverview(state, nodesStats, json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), nodesInfo, nil, resourceStats)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}
	nodes := overviewCPUNodeFields(t, body)

	n1 := nodes["node-1"]
	assertFloatPtr(t, "node1 cpu_percent", n1.CPUPercent, floatPtr(12.34))
	if n1.CPUSource != CPUSourceResourceTracker {
		t.Errorf("node1 cpu_source = %q, want %q", n1.CPUSource, CPUSourceResourceTracker)
	}
	assertFloatPtr(t, "node1 resource_cpu_percent", n1.ResourceCPUPercent, floatPtr(12.34))
	if n1.OSCPUPercent != nil || n1.ProcessCPUPercent != nil {
		t.Errorf("node1 os/process = %v/%v, want nil sentinels", n1.OSCPUPercent, n1.ProcessCPUPercent)
	}

	n2 := nodes["node-2"]
	assertFloatPtr(t, "node2 cpu_percent", n2.CPUPercent, floatPtr(11))
	if n2.CPUSource != CPUSourceProcess {
		t.Errorf("node2 cpu_source = %q, want %q", n2.CPUSource, CPUSourceProcess)
	}
	if n2.ResourceCPUPercent != nil || n2.OSCPUPercent != nil {
		t.Errorf("node2 resource/os = %v/%v, want nil", n2.ResourceCPUPercent, n2.OSCPUPercent)
	}
	assertIntPtr(t, "node2 process_cpu_percent", n2.ProcessCPUPercent, intPtr(11))

	n3 := nodes["node-3"]
	assertFloatPtr(t, "node3 cpu_percent", n3.CPUPercent, floatPtr(25))
	if n3.CPUSource != CPUSourceOS {
		t.Errorf("node3 cpu_source = %q, want %q", n3.CPUSource, CPUSourceOS)
	}
	assertIntPtr(t, "node3 os_cpu_percent", n3.OSCPUPercent, intPtr(25))
	assertIntPtr(t, "node3 process_cpu_percent", n3.ProcessCPUPercent, intPtr(9))
}

func TestClusterOverviewNodeCPUAllUnavailableSerializesNull(t *testing.T) {
	state := json.RawMessage(`{"cluster_manager_node":"n1","routing_table":{"indices":{}},"blocks":{"indices":{}}}`)
	nodesInfo := json.RawMessage(`{"nodes":{"n1":{"version":"9.4.3","os":{"available_processors":4},"jvm":{"version":"21"}}}}`)
	nodesStats := json.RawMessage(`{"nodes":{"n1":{"name":"node-1","roles":["data"],"os":{"cpu":{"percent":-1}},"process":{"cpu":{"percent":-1}},"jvm":{"mem":{}},"fs":{"total":{"total_in_bytes":0}}}}}`)

	body, err := ClusterOverview(state, nodesStats, json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`), nodesInfo, nil, nil)
	if err != nil {
		t.Fatalf("ClusterOverview: %v", err)
	}
	nodes := overviewCPUNodeFields(t, body)
	n1 := nodes["node-1"]
	if n1.CPUPercent != nil || n1.CPUSource != "" || n1.ResourceCPUPercent != nil || n1.OSCPUPercent != nil || n1.ProcessCPUPercent != nil {
		t.Errorf("all-unavailable CPU = %+v, want null/empty", n1)
	}
	if !strings.Contains(string(body), `"cpu_percent":null`) {
		t.Errorf("body = %s, want cpu_percent:null", body)
	}
}
