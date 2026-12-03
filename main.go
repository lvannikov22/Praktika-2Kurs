package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type Replica struct {
	ID      string    `json:"id"`
	Address string    `json:"address"`
	Started time.Time `json:"started_at"`
	Uptime  string    `json:"uptime"`
	State   string    `json:"state"`
}
type Node struct {
	URL      string    `json:"url"`
	State    string    `json:"state"`
	Replicas []Replica `json:"replicas"`
	Error    string    `json:"error,omitempty"`
}
type Launch struct {
	ID      string `json:"id"`
	Listen  string `json:"listen"`
	DelayMS int    `json:"delay_ms"`
}
type process struct {
	replica Replica
	cmd     *exec.Cmd
}
type agent struct {
	mu         sync.Mutex
	items      map[string]*process
	host       string
	executable string
}

var token string
var client = &http.Client{Timeout: 2 * time.Second}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Print(err)
	}
}
func auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		got := strings.TrimPrefix(header, "Bearer ")
		if !strings.HasPrefix(header, "Bearer ") || token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorized", 401)
			return
		}
		next(w, r)
	}
}
func request(method, address string, body any, result any) error {
	var data io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		data = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, address, data)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func (a *agent) list(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "method not allowed", 405)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	items := []Replica{}
	for _, p := range a.items {
		v := p.replica
		v.Uptime = time.Since(v.Started).Round(time.Second).String()
		items = append(items, v)
	}
	reply(w, items)
}
func (a *agent) launch(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	var cfg Launch
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&cfg) != nil || len(cfg.ID) != 32 || cfg.Listen == "" || cfg.DelayMS < 0 || cfg.DelayMS > 10000 {
		http.Error(w, "invalid configuration", 400)
		return
	}
	// The port is chosen by the agent; the controller supplies the bind interface and service configuration.
	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.Listen, "0"))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.items[cfg.ID]; ok {
		http.Error(w, "duplicate ID", 409)
		return
	}
	cmd := exec.Command(a.executable, "workload", "-listen", net.JoinHostPort(cfg.Listen, strconv.Itoa(port)), "-id", cfg.ID, "-delay", strconv.Itoa(cfg.DelayMS))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	p := &process{ReplicaFor(cfg.ID, net.JoinHostPort("127.0.0.1", strconv.Itoa(port))), cmd}
	a.items[cfg.ID] = p
	go func() {
		err := cmd.Wait()
		a.mu.Lock()
		if a.items[cfg.ID] == p {
			delete(a.items, cfg.ID)
		}
		a.mu.Unlock()
		log.Printf("replica %s exited: %v", cfg.ID, err)
	}()
	reply(w, p.replica)
}
func ReplicaFor(id, address string) Replica {
	return Replica{ID: id, Address: address, Started: time.Now(), State: "running"}
}
func (a *agent) remove(w http.ResponseWriter, r *http.Request) {
	if r.Method != "DELETE" {
		http.Error(w, "method not allowed", 405)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/replicas/")
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.items[id]
	if p == nil {
		http.Error(w, "not found", 404)
		return
	}
	if err := p.cmd.Process.Kill(); err != nil && !strings.Contains(err.Error(), "already finished") {
		http.Error(w, err.Error(), 500)
		return
	}
	reply(w, map[string]string{"status": "stopping"})
}

func (a *agent) stopAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, p := range a.items {
		if err := p.cmd.Process.Kill(); err != nil && !strings.Contains(err.Error(), "already finished") {
			log.Printf("stop replica %s: %v", id, err)
		}
	}
}

func (a *agent) proxy(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/proxy/"), "/", 2)
	a.mu.Lock()
	p := a.items[parts[0]]
	a.mu.Unlock()
	if p == nil {
		http.Error(w, "replica not found", http.StatusNotFound)
		return
	}
	target := &url.URL{Scheme: "http", Host: p.replica.Address}
	r.URL.Path = "/"
	if len(parts) == 2 {
		r.URL.Path += parts[1]
	}
	httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
}

type controller struct {
	mu                        sync.RWMutex
	nodes                     []Node
	desired, minimum, maximum int
	bind                      string
	delay                     int
	active                    atomic.Int64
	rr                        atomic.Uint64
	lastScale                 time.Time
	auto                      bool
}

func (c *controller) status(w http.ResponseWriter, r *http.Request) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	reply(w, map[string]any{"desired": c.desired, "minimum": c.minimum, "maximum": c.maximum, "active_requests": c.active.Load(), "nodes": c.nodes})
}
func (c *controller) scale(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	var x struct {
		Replicas int `json:"replicas"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&x) != nil {
		http.Error(w, "invalid JSON", 400)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if x.Replicas < c.minimum || x.Replicas > c.maximum {
		http.Error(w, "outside min/max", 400)
		return
	}
	c.desired = x.Replicas
	c.lastScale = time.Now()
	reply(w, map[string]int{"desired": c.desired})
}
func validNode(s string) bool {
	u, e := url.Parse(s)
	return e == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}
func (c *controller) addNode(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	var x struct {
		URL string `json:"url"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&x) != nil || !validNode(x.URL) {
		http.Error(w, "invalid node URL", 400)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.nodes {
		if n.URL == x.URL {
			http.Error(w, "node exists", 409)
			return
		}
	}
	c.nodes = append(c.nodes, Node{URL: x.URL, State: "unknown", Replicas: []Replica{}})
	reply(w, x)
}
func (c *controller) proxy(w http.ResponseWriter, r *http.Request) {
	c.mu.RLock()
	type targetReplica struct {
		node    string
		replica Replica
	}
	var replicas []targetReplica
	for _, n := range c.nodes {
		if n.State == "online" {
			for _, replica := range n.Replicas {
				replicas = append(replicas, targetReplica{node: n.URL, replica: replica})
			}
		}
	}
	c.mu.RUnlock()
	if len(replicas) == 0 {
		http.Error(w, "no replicas available", 503)
		return
	}
	selected := replicas[(c.rr.Add(1)-1)%uint64(len(replicas))]
	target, _ := url.Parse(selected.node)
	c.active.Add(1)
	defer c.active.Add(-1)
	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		req.URL.Path = "/proxy/" + selected.replica.ID + req.URL.Path
		req.Header.Set("Authorization", "Bearer "+token)
	}
	proxy.ServeHTTP(w, r)
}
func (c *controller) reconcile() {
	c.mu.RLock()
	urls := make([]string, 0, len(c.nodes))
	for _, n := range c.nodes {
		urls = append(urls, n.URL)
	}
	c.mu.RUnlock()

	total := 0
	for _, nodeURL := range urls {
		var replicas []Replica
		err := request("GET", nodeURL+"/replicas", nil, &replicas)
		c.mu.Lock()
		for i := range c.nodes {
			if c.nodes[i].URL != nodeURL {
				continue
			}
			if err != nil {
				c.nodes[i].State = "offline"
				c.nodes[i].Error = err.Error()
				c.nodes[i].Replicas = []Replica{}
			} else {
				c.nodes[i].State = "online"
				c.nodes[i].Error = ""
				c.nodes[i].Replicas = replicas
				total += len(replicas)
			}
			break
		}
		c.mu.Unlock()
		if err != nil {
			continue
		}
	}
	c.mu.Lock()
	desired, minimum, maximum, auto, lastScale := c.desired, c.minimum, c.maximum, c.auto, c.lastScale
	nodes := append([]Node(nil), c.nodes...)
	c.mu.Unlock()
	if auto && time.Since(lastScale) > 15*time.Second {
		if c.active.Load() > int64(total*2) && desired < maximum {
			desired++
			lastScale = time.Now()
		} else if c.active.Load() == 0 && desired > minimum {
			desired--
			lastScale = time.Now()
		}
		c.mu.Lock()
		c.desired, c.lastScale = desired, lastScale
		c.mu.Unlock()
	}
	if total < desired {
		best := -1
		for i, n := range nodes {
			if n.State == "online" && (best < 0 || len(n.Replicas) < len(nodes[best].Replicas)) {
				best = i
			}
		}
		if best >= 0 {
			cfg := Launch{ID: newID(), Listen: c.bind, DelayMS: c.delay}
			var rep Replica
			if err := request("POST", nodes[best].URL+"/replicas", cfg, &rep); err != nil {
				log.Printf("launch: %v", err)
			}
		}
		return
	}
	if total > desired {
		best := -1
		for i, n := range nodes {
			if n.State == "online" && len(n.Replicas) > 0 && (best < 0 || len(n.Replicas) > len(nodes[best].Replicas)) {
				best = i
			}
		}
		if best >= 0 {
			n := nodes[best]
			if err := request("DELETE", n.URL+"/replicas/"+n.Replicas[0].ID, nil, nil); err != nil {
				log.Printf("remove: %v", err)
			}
		}
	}
}
func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: cluster agent|controller|workload [flags]")
	}
	mode := os.Args[1]
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:8080", "HTTP listen address")
	host := fs.String("host", "127.0.0.1", "agent address advertised to controller")
	nodes := fs.String("nodes", "", "comma-separated agent URLs")
	bind := fs.String("workload-bind", "127.0.0.1", "workload bind interface on agents")
	desired := fs.Int("replicas", 2, "initial desired replicas")
	min := fs.Int("min", 1, "minimum replicas")
	max := fs.Int("max", 10, "maximum replicas")
	delay := fs.Int("delay", 100, "workload delay in milliseconds")
	auto := fs.Bool("auto", true, "enable autoscaling")
	id := fs.String("id", "", "replica ID")
	fs.Parse(os.Args[2:])
	token = os.Getenv("CLUSTER_TOKEN")
	if len(token) < 16 {
		log.Fatal("CLUSTER_TOKEN must contain at least 16 characters")
	}
	mux := http.NewServeMux()
	switch mode {
	case "workload":
		mux.HandleFunc("/", auth(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(time.Duration(*delay) * time.Millisecond)
			reply(w, map[string]any{"replica_id": *id, "message": "workload completed"})
		}))
	case "agent":
		exe, err := os.Executable()
		if err != nil {
			log.Fatal(err)
		}
		a := &agent{items: map[string]*process{}, host: *host, executable: exe}
		mux.HandleFunc("/replicas", auth(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				a.list(w, r)
			} else {
				a.launch(w, r)
			}
		}))
		mux.HandleFunc("/replicas/", auth(a.remove))
		mux.HandleFunc("/proxy/", auth(a.proxy))
		go func() {
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
			<-sig
			a.stopAll()
		}()
	case "controller":
		if *min < 0 || *max < 1 || *desired < *min || *desired > *max || *delay < 0 || *delay > 10000 {
			log.Fatal("invalid replica limits or delay")
		}
		c := &controller{desired: *desired, minimum: *min, maximum: *max, bind: *bind, delay: *delay, auto: *auto, lastScale: time.Now()}
		if *nodes != "" {
			for _, n := range strings.Split(*nodes, ",") {
				if !validNode(n) {
					log.Fatal("invalid node URL: ", n)
				}
				c.nodes = append(c.nodes, Node{URL: n, State: "unknown", Replicas: []Replica{}})
			}
		}
		mux.HandleFunc("/status", auth(c.status))
		mux.HandleFunc("/scale", auth(c.scale))
		mux.HandleFunc("/nodes", auth(c.addNode))
		mux.HandleFunc("/", c.proxy)
		go func() {
			for {
				c.reconcile()
				time.Sleep(2 * time.Second)
			}
		}()
	default:
		log.Fatal("unknown mode")
	}
	server := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second}
	log.Printf("%s listening on %s", mode, *listen)
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		log.Printf("server shutdown: %v", err)
	}
}
