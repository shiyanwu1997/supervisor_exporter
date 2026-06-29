package main

import (
	"context"
	"encoding/xml"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const version = "1.0.0"

var (
	listenAddr     = flag.String("web.listen-address", ":9266", "监听地址（生产环境请绑定内网 IP，如 10.x.x.x:9266）")
	supervisorSock = flag.String("supervisor.sock", "/etc/supervisord.d/supervisor.sock", "supervisor Unix Socket")

	failCount atomic.Int32
	logger    = log.New(os.Stdout, "", log.Ldate|log.Ltime|log.Lmicroseconds)
)

// ---------- 指标定义 ----------

var (
	processStateDesc = prometheus.NewDesc(
		"supervisor_process_state",
		"进程状态 1=正常(RUNNING/STARTING/STOPPED) 0=异常(BACKOFF/STOPPING/EXITED/FATAL/UNKNOWN)",
		[]string{"name"}, nil,
	)
	processCountDesc = prometheus.NewDesc(
		"supervisor_process_total",
		"supervisor 管理的进程总数",
		nil, nil,
	)
	exporterUpDesc = prometheus.NewDesc(
		"supervisor_exporter_up",
		"采集状态 (1=正常, 0=异常)",
		nil, nil,
	)
	lastScrapeDesc = prometheus.NewDesc(
		"supervisor_exporter_last_scrape_ts",
		"最后一次成功采集的 Unix 时间戳",
		nil, nil,
	)
)

// ---------- 线程安全的状态存储 ----------

type stateStore struct {
	mu         sync.RWMutex
	states     map[string]float64
	up         float64
	lastScrape float64
}

func (s *stateStore) update(states map[string]float64) {
	s.mu.Lock()
	s.states = states
	s.up = 1
	s.lastScrape = float64(time.Now().UnixNano()) / 1e9
	s.mu.Unlock()
}

func (s *stateStore) markDown() {
	s.mu.Lock()
	s.up = 0
	s.mu.Unlock()
}

func (s *stateStore) Describe(ch chan<- *prometheus.Desc) {
	ch <- processStateDesc
	ch <- processCountDesc
	ch <- exporterUpDesc
	ch <- lastScrapeDesc
}

func (s *stateStore) Collect(ch chan<- prometheus.Metric) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for name, state := range s.states {
		ch <- prometheus.MustNewConstMetric(processStateDesc, prometheus.GaugeValue, state, name)
	}
	ch <- prometheus.MustNewConstMetric(processCountDesc, prometheus.GaugeValue, float64(len(s.states)))
	ch <- prometheus.MustNewConstMetric(exporterUpDesc, prometheus.GaugeValue, s.up)
	ch <- prometheus.MustNewConstMetric(lastScrapeDesc, prometheus.GaugeValue, s.lastScrape)
}

// ---------- XML-RPC ----------

type xmlFault struct {
	Value struct {
		Struct []struct {
			Name  string `xml:"name"`
			Value string `xml:"value>string"`
		} `xml:"struct>member"`
	} `xml:"value"`
}

func (f *xmlFault) Error() string {
	for _, m := range f.Value.Struct {
		if m.Name == "faultString" {
			return m.Value
		}
	}
	return "unknown fault"
}

type xmlRPCResponse struct {
	Fault  *xmlFault `xml:"fault"`
	Params []struct {
		Value struct {
			Array struct {
				Data []struct {
					Struct []struct {
						Name  string `xml:"name"`
						Value string `xml:"value>string"`
					} `xml:"struct>member"`
				} `xml:"data>value"`
			} `xml:"array"`
		} `xml:"value"`
	} `xml:"params>param"`
}

// ---------- XML-RPC Client ----------

var rpcClient = &http.Client{Timeout: 5 * time.Second}

func initRPCClient(sock string) {
	rpcClient.Transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		MaxIdleConns:          1,
		IdleConnTimeout:       60 * time.Second,
		DisableCompression:    true,
		ResponseHeaderTimeout: 5 * time.Second,
	}
}

func callXMLRPC(method string) (*xmlRPCResponse, error) {
	body := fmt.Sprintf(`<?xml version="1.0"?><methodCall><methodName>%s</methodName><params/></methodCall>`, method)
	resp, err := rpcClient.Post("http://unix/RPC2", "text/xml", strings.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("RPC POST: %w", err)
	}
	defer resp.Body.Close()

	var r xmlRPCResponse
	if err := xml.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("XML decode: %w", err)
	}
	if r.Fault != nil {
		return nil, r.Fault
	}
	return &r, nil
}

// ---------- 采集 ----------

func scrape(store *stateStore) error {
	start := time.Now()

	r, err := callXMLRPC("supervisor.getAllProcessInfo")
	if err != nil {
		return fmt.Errorf("xmlrpc: %w", err)
	}

	states := make(map[string]float64)
	running := 0

	if len(r.Params) > 0 {
		for _, item := range r.Params[0].Value.Array.Data {
			var group, name, statename string
			for _, m := range item.Struct {
				switch m.Name {
				case "group":
					group = m.Value
				case "name":
					name = m.Value
				case "statename":
					statename = m.Value
				}
			}
			if name == "" {
				continue
			}
			// 用 group:name 做唯一标识（防止 process_name=%(process_num)02d 冲突）
			key := name
			if group != "" && group != name {
				key = group + ":" + name
			}
			// 官方状态: STOPPED(0→不告警) / STARTING(10) / RUNNING(20) / BACKOFF(30)
			//            STOPPING(40) / EXITED(100) / FATAL(200) / UNKNOWN(1000)
			state := 0.0
			if statename == "RUNNING" || statename == "STARTING" || statename == "STOPPED" {
				state = 1.0
				running++
			}
			states[key] = state
		}
	}

	store.update(states)
	failCount.Store(0)

	logger.Printf("OK | 耗时=%v | 总进程=%d | RUNNING=%d | 异常=%d",
		time.Since(start), len(states), running, len(states)-running)
	return nil
}

func main() {
	flag.Parse()

	runtime.GOMAXPROCS(1)
	initRPCClient(*supervisorSock)

	store := &stateStore{states: make(map[string]float64)}

	registry := prometheus.NewRegistry()
	registry.MustRegister(store)

	logger.Printf("启动 | sock=%s | listen=%s | GOMAXPROCS=1", *supervisorSock, *listenAddr)

	if err := scrape(store); err != nil {
		store.markDown()
		failCount.Add(1)
		logger.Printf("首次采集失败: %v", err)
	}

	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Printf("PANIC (已恢复): %v", r)
						store.markDown()
					}
				}()
				if err := scrape(store); err != nil {
					fc := failCount.Add(1)
					if fc >= 3 {
						store.markDown()
					}
					logger.Printf("FAIL (连续 %d 次): %v", fc, err)
				}
			}()
		}
	}()

	router := http.NewServeMux()
	router.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><head><title>Supervisor Exporter</title></head>
<body><h1>Supervisor Exporter</h1><p><a href="/metrics">Metrics</a></p></body></html>`)
	}))
	router.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	router.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		store.mu.RLock()
		up := store.up
		store.mu.RUnlock()
		if up == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, "unhealthy")
			return
		}
		fmt.Fprint(w, "ok")
	})
	router.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, version)
	})

	srv := &http.Server{
		Addr:         *listenAddr,
		Handler:      router,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  30 * time.Second,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		sig := <-sigCh
		logger.Printf("收到信号 %v，正在退出...", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()

	logger.Printf("HTTP 就绪: %s", *listenAddr)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		logger.Fatalf("退出: %v", err)
	}
	logger.Println("已退出")
}
