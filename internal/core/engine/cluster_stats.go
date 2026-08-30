package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/theo-mrn/vigie/internal/core/cluster"
)

// The kubelet stats summary (GET /api/v1/nodes/<node>/proxy/stats/summary),
// decoded with the few fields cluster monitoring needs: the module does not
// depend on k8s.io/kubelet for them.

// statsSummary is the part of the kubelet summary read by Vigie.
type statsSummary struct {
	Node statsNode  `json:"node"`
	Pods []statsPod `json:"pods"`
}

// statsNode is the node part of the summary.
type statsNode struct {
	FS      *statsFS      `json:"fs"`
	Runtime *statsRuntime `json:"runtime"`
}

// statsRuntime is the container runtime part of the node summary.
type statsRuntime struct {
	ImageFS *statsFS `json:"imageFs"`
}

// statsPod is one pod of the summary, with its volumes.
type statsPod struct {
	PodRef  statsRef      `json:"podRef"`
	Volumes []statsVolume `json:"volume"`
}

// statsRef names a pod or a volume claim.
type statsRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// statsVolume is one volume of a pod; PVCRef is set for claims only.
type statsVolume struct {
	statsFS
	Name   string    `json:"name"`
	PVCRef *statsRef `json:"pvcRef"`
}

// statsFS is the fill of a filesystem (kubelet FsStats).
type statsFS struct {
	Time           metav1.Time `json:"time"`
	AvailableBytes int64       `json:"availableBytes"`
	CapacityBytes  int64       `json:"capacityBytes"`
	UsedBytes      int64       `json:"usedBytes"`
	Inodes         int64       `json:"inodes"`
	InodesUsed     int64       `json:"inodesUsed"`
}

// usage converts the kubelet figures, dating them now when the kubelet did
// not.
func (f *statsFS) usage(now time.Time) FSUsage {
	t := f.Time.Time
	if t.IsZero() {
		t = now
	}
	return FSUsage{
		Time: t, UsedBytes: f.UsedBytes, CapacityBytes: f.CapacityBytes, AvailableBytes: f.AvailableBytes,
		Inodes: f.Inodes, InodesUsed: f.InodesUsed,
	}
}

// decodeSummary decodes a kubelet stats summary.
func decodeSummary(raw []byte) (*statsSummary, error) {
	var s statsSummary
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("decode kubelet stats: %w", err)
	}
	return &s, nil
}

// nodeDiskSample is what one summary says about a node's disks.
type nodeDiskSample struct {
	fs, imageFS *FSUsage
	volumes     []VolumeUsage
}

// diskSample extracts the node filesystems and the claim volumes of a
// summary. The image filesystem is kept only when it is a separate one.
func (s *statsSummary) diskSample(node string, now time.Time) nodeDiskSample {
	var out nodeDiskSample
	if f := s.Node.FS; f != nil && f.CapacityBytes > 0 {
		u := f.usage(now)
		out.fs = &u
	}
	if r := s.Node.Runtime; r != nil && r.ImageFS != nil && r.ImageFS.CapacityBytes > 0 &&
		(out.fs == nil || r.ImageFS.CapacityBytes != out.fs.CapacityBytes) {
		u := r.ImageFS.usage(now)
		out.imageFS = &u
	}
	seen := map[statsRef]bool{}
	for i := range s.Pods {
		p := &s.Pods[i]
		for j := range p.Volumes {
			v := &p.Volumes[j]
			if v.PVCRef == nil || v.PVCRef.Name == "" || v.CapacityBytes <= 0 || seen[*v.PVCRef] {
				continue
			}
			seen[*v.PVCRef] = true
			out.volumes = append(out.volumes, VolumeUsage{
				Namespace: v.PVCRef.Namespace, PVC: v.PVCRef.Name,
				Pod: p.PodRef.Name, Node: node, FSUsage: v.usage(now),
			})
		}
	}
	return out
}

// defaultStatsFetcher reads the summary through the API server's node proxy.
func defaultStatsFetcher(ctx context.Context, s *cluster.Session, node string) ([]byte, error) {
	rc := s.Clientset().CoreV1().RESTClient()
	if c, ok := rc.(*rest.RESTClient); s.RESTConfig() == nil || rc == nil || (ok && c == nil) {
		return nil, errNoRESTConfig // fake clients
	}
	raw, err := rc.Get().
		Resource("nodes").Name(node).SubResource("proxy").Suffix("stats/summary").
		DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("kubelet stats of %s: %w", node, err)
	}
	return raw, nil
}
