// Command scale is a Kubernetes API server without a cluster: it serves
// thousands of generated pods, and what goes with them, to measure Vigie.
//
//	go run ./test/scale -pods 10000 -kubeconfig /tmp/scale.yaml
//	KUBECONFIG=/tmp/scale.yaml vigie -A --pprof :6060
//
// It answers reads in the formats of a real server (protobuf, streamed
// lists), changes -churn pods a second, and refuses writes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/streaming"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	restwatch "k8s.io/client-go/rest/watch"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func main() {
	pods := flag.Int("pods", 10000, "pods to serve")
	churn := flag.Int("churn", 20, "pods that change every second")
	addr := flag.String("addr", "127.0.0.1:0", "address to listen on")
	kubeconfig := flag.String("kubeconfig", "", "kubeconfig to write")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, *pods, *churn, *addr, *kubeconfig)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "scale:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, pods, churn int, addr, kubeconfig string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	url := "http://" + ln.Addr().String()
	if kubeconfig != "" {
		c := clientcmdapi.NewConfig()
		c.Clusters["scale"] = &clientcmdapi.Cluster{Server: url}
		c.AuthInfos["scale"] = &clientcmdapi.AuthInfo{}
		c.Contexts["scale"] = &clientcmdapi.Context{Cluster: "scale", AuthInfo: "scale"}
		c.CurrentContext = "scale"
		if err := clientcmd.WriteToFile(*c, kubeconfig); err != nil {
			return err
		}
	}
	s := newStore(pods)
	go s.churn(ctx, churn)
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	fmt.Printf("%d pods on %s\n", pods, url)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *store) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, version.Info{Major: "1", Minor: "36", GitVersion: "v1.36.1"})
	})
	mux.HandleFunc("GET /api", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, metav1.APIVersions{TypeMeta: metav1.TypeMeta{Kind: "APIVersions"}, Versions: []string{"v1"}})
	})
	mux.HandleFunc("GET /apis", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, s.groups()) })
	mux.HandleFunc("GET /api/v1", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, s.resources("v1")) })
	mux.HandleFunc("GET /apis/{group}/{version}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, s.resources(r.PathValue("group")+"/"+r.PathValue("version")))
	})
	mux.HandleFunc("GET /api/v1/{path...}", func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, "v1") })
	mux.HandleFunc("GET /apis/{group}/{version}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		s.serve(w, r, r.PathValue("group")+"/"+r.PathValue("version"))
	})
	mux.HandleFunc("POST /apis/authorization.k8s.io/v1/{review}", review)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		status(w, http.StatusNotFound, metav1.StatusReasonNotFound, r.Method+" "+r.URL.Path+" is not served")
	})
	return mux
}

// review allows everything: writes are refused when they come.
func review(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("review") == "selfsubjectrulesreviews" {
		writeJSON(w, authorizationv1.SelfSubjectRulesReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SelfSubjectRulesReview"},
			Status:   authorizationv1.SubjectRulesReviewStatus{ResourceRules: []authorizationv1.ResourceRule{{Verbs: []string{"*"}, APIGroups: []string{"*"}, Resources: []string{"*"}}}},
		})
		return
	}
	writeJSON(w, authorizationv1.SelfSubjectAccessReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SelfSubjectAccessReview"},
		Status:   authorizationv1.SubjectAccessReviewStatus{Allowed: true},
	})
}

// request is a read of a kind.
type request struct {
	kind            *kind
	namespace, name string
	labels          labels.Selector
	fields          fields.Selector
	metadataOnly    bool
	protobuf        bool
}

func (s *store) serve(w http.ResponseWriter, r *http.Request, gv string) {
	parts := strings.Split(r.PathValue("path"), "/")
	req := request{}
	if parts[0] == "namespaces" && len(parts) > 2 {
		req.namespace, parts = parts[1], parts[2:]
	}
	if req.kind = s.kinds[gv+"/"+parts[0]]; req.kind == nil {
		status(w, http.StatusNotFound, metav1.StatusReasonNotFound, "no kind "+gv+" "+parts[0])
		return
	}
	if len(parts) > 1 {
		req.name = parts[1]
	}
	q, accept := r.URL.Query(), r.Header.Get("Accept")
	req.metadataOnly = strings.Contains(accept, "as=PartialObjectMetadata")
	req.protobuf = strings.HasPrefix(accept, runtime.ContentTypeProtobuf) && !req.metadataOnly && req.kind.typed
	var err, err2 error
	req.labels, err = labels.Parse(q.Get("labelSelector"))
	req.fields, err2 = fields.ParseSelector(q.Get("fieldSelector"))
	if err := errors.Join(err, err2); err != nil {
		status(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, err.Error())
		return
	}
	switch {
	case len(parts) == 3 && parts[2] == "log":
		_, _ = w.Write([]byte(falcoLog(parts[1], s.sample)))
	case len(parts) > 2:
		status(w, http.StatusNotFound, metav1.StatusReasonNotFound, "no "+strings.Join(parts[2:], "/"))
	case req.name != "":
		s.get(w, req)
	case q.Get("watch") == "true" || q.Get("watch") == "1":
		s.watch(w, r, req)
	default:
		s.list(w, req, q.Get("limit"), q.Get("continue"))
	}
}

func (req *request) matches(o object) bool {
	if req.namespace != "" && o.GetNamespace() != req.namespace || !req.labels.Matches(labels.Set(o.GetLabels())) {
		return false
	}
	return req.fields.Empty() || req.fields.Matches(fieldsOf(o))
}

// view is what is sent of an object.
func (req *request) view(o object) runtime.Object {
	if !req.metadataOnly {
		return o
	}
	p := meta.AsPartialObjectMetadata(o)
	p.TypeMeta = metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadata"}
	return p
}

func (s *store) get(w http.ResponseWriter, req request) {
	s.mu.RLock()
	i := slices.IndexFunc(req.kind.objects, func(o object) bool { return o.GetName() == req.name && o.GetNamespace() == req.namespace })
	var o object
	if i >= 0 {
		o = req.kind.objects[i]
	}
	s.mu.RUnlock()
	if o == nil {
		status(w, http.StatusNotFound, metav1.StatusReasonNotFound, req.kind.resource+" \""+req.name+"\" not found")
		return
	}
	req.write(w, req.view(o))
}

func (s *store) list(w http.ResponseWriter, req request, limit, token string) {
	s.mu.RLock()
	all, rv := slices.Clone(req.kind.objects), s.version
	s.mu.RUnlock()
	from, _ := strconv.Atoi(token)
	most, _ := strconv.Atoi(limit)
	var items []runtime.Object
	next := ""
	for i := from; i < len(all); i++ {
		if !req.matches(all[i]) {
			continue
		}
		if most > 0 && len(items) == most {
			next = strconv.Itoa(i)
			break
		}
		items = append(items, req.view(all[i]))
	}
	lm := metav1.ListMeta{ResourceVersion: strconv.Itoa(rv), Continue: next}
	if !req.protobuf {
		tm := metav1.TypeMeta{APIVersion: req.kind.gv.String(), Kind: req.kind.name + "List"}
		if req.metadataOnly {
			tm = metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList"}
		}
		if items == nil {
			items = []runtime.Object{}
		}
		writeJSON(w, struct {
			metav1.TypeMeta `json:",inline"`
			metav1.ListMeta `json:"metadata"`
			Items           []runtime.Object `json:"items"`
		}{tm, lm, items})
		return
	}
	list, err := scheme.Scheme.New(req.kind.gv.WithKind(req.kind.name + "List"))
	if err == nil {
		err = meta.SetList(list, items)
	}
	if err != nil {
		status(w, http.StatusInternalServerError, metav1.StatusReasonInternalError, err.Error())
		return
	}
	if m, err := meta.ListAccessor(list); err == nil {
		m.SetResourceVersion(lm.ResourceVersion)
		m.SetContinue(next)
	}
	req.write(w, list)
}

func (req *request) serializer() runtime.SerializerInfo {
	media := runtime.ContentTypeJSON
	if req.protobuf {
		media = runtime.ContentTypeProtobuf
	}
	info, _ := runtime.SerializerInfoForMediaType(scheme.Codecs.SupportedMediaTypes(), media)
	return info
}

func (req *request) write(w http.ResponseWriter, o runtime.Object) {
	if !req.protobuf {
		writeJSON(w, o)
		return
	}
	info := req.serializer()
	w.Header().Set("Content-Type", info.MediaType)
	_ = scheme.Codecs.EncoderForVersion(info.Serializer, req.kind.gv).Encode(o, w)
}

// initialEventsEnd marks the end of a streamed list.
const initialEventsEnd = "k8s.io/initial-events-end"

func (s *store) watch(w http.ResponseWriter, r *http.Request, req request) {
	if req.kind.unwatched {
		status(w, http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed, "watch is not supported")
		return
	}
	events, all, rv, cancel := s.subscribe(req.kind)
	defer cancel()

	info := req.serializer()
	media := info.MediaType
	if req.protobuf {
		media += ";stream=watch"
	}
	w.Header().Set("Content-Type", media)
	w.WriteHeader(http.StatusOK)
	flush := http.NewResponseController(w).Flush
	embedded := runtime.Encoder(info.Serializer)
	if req.protobuf {
		embedded = scheme.Codecs.EncoderForVersion(info.Serializer, req.kind.gv)
	}
	enc := restwatch.NewEncoder(streaming.NewEncoder(info.StreamSerializer.NewFrameWriter(w), info.StreamSerializer.Serializer), embedded)
	if r.URL.Query().Get("sendInitialEvents") == "true" {
		for _, o := range all {
			if req.matches(o) && enc.Encode(&watch.Event{Type: watch.Added, Object: req.view(o)}) != nil {
				return
			}
		}
		mark := req.kind.empty()
		mark.SetResourceVersion(strconv.Itoa(rv))
		mark.SetAnnotations(map[string]string{initialEventsEnd: "true"})
		if enc.Encode(&watch.Event{Type: watch.Bookmark, Object: req.view(mark)}) != nil {
			return
		}
	}
	for {
		if flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case o := <-events:
			if req.matches(o) && enc.Encode(&watch.Event{Type: watch.Modified, Object: req.view(o)}) != nil {
				return
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func status(w http.ResponseWriter, code int32, reason metav1.StatusReason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(int(code))
	_ = json.NewEncoder(w).Encode(metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusFailure, Code: code, Reason: reason, Message: msg,
	})
}
