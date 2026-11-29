package service

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startAndWait runs svc.Start in the background and waits until GET path
// answers 200, failing fast if Start exits first.
func startAndWait(t *testing.T, svc Service, port, path string) chan error {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- svc.Start() }()

	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			require.NoError(t, err, "Start exited early")
			require.FailNow(t, "Start exited early")
		default:
		}
		resp, err := http.Get("http://127.0.0.1:" + port + path)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond)

	return done
}

func requireStops(t *testing.T, done chan error) {
	t.Helper()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(httpShutdownTimeout + 2*time.Second):
		t.Fatal("Start did not return after context cancel")
	}
}

func TestNew_LocalDebugWithLambdaRuntimeAPIDoesNotRequireRoutingType(t *testing.T) {
	for name, tc := range map[string]struct {
		env  bool
		opts []Option
	}{
		"LOCAL_DEBUG env":           {env: true},
		"WithLocalDebugMode option": {opts: []Option{WithLocalDebugMode()}},
	} {
		t.Run(name, func(t *testing.T) {
			clearRuntimeEnv(t)
			port := freePort(t)
			t.Setenv("PORT", port)
			t.Setenv(lambdaRuntimeAPIEnv, "127.0.0.1:9001")
			if tc.env {
				t.Setenv("LOCAL_DEBUG", "true")
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			svc, err := New(ctx, append([]Option{WithRoutes(pingRoutes)}, tc.opts...)...)
			require.NoError(t, err, "local debug serves HTTP, so a missing routing type must not fail New")

			done := startAndWait(t, svc, port, "/ping")
			cancel()
			requireStops(t, done)
		})
	}
}

// Local debug and Yandex serve through serveHTTP, so a cancelled service
// context stops them like the plain HTTP mode.
func TestStart_LocalDebugAndYandexStopOnContextCancel(t *testing.T) {
	for name, env := range map[string][2]string{
		"local debug": {"LOCAL_DEBUG", "true"},
		"yandex":      {cloudProviderEnv, cloudProviderYandex},
	} {
		t.Run(name, func(t *testing.T) {
			clearRuntimeEnv(t)
			port := freePort(t)
			t.Setenv("PORT", port)
			t.Setenv(env[0], env[1])

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			svc, err := New(ctx, WithRoutes(pingRoutes))
			require.NoError(t, err)

			done := startAndWait(t, svc, port, "/ping")
			cancel()
			requireStops(t, done)
		})
	}
}

func TestStart_EchoStreamingFlushesOutsideLocalDebug(t *testing.T) {
	clearRuntimeEnv(t)
	port := freePort(t)
	t.Setenv("PORT", port)

	release := make(chan struct{})
	routes := func(router HttpAdapterRouter) error {
		router.GET("/stream", func(h HttpAdapter) error {
			w := h.Writer()
			_, _ = w.Write([]byte("chunk1"))
			w.Flush()
			select {
			case <-release:
			case <-time.After(5 * time.Second):
			}
			_, _ = w.Write([]byte("chunk2"))
			return nil
		})
		return pingRoutes(router)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, err := New(ctx, WithRoutes(routes), UseResponseStreaming(true))
	require.NoError(t, err)

	done := startAndWait(t, svc, port, "/ping")

	first := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://127.0.0.1:" + port + "/stream")
		if err != nil {
			first <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		buf := make([]byte, len("chunk1"))
		_, err = io.ReadFull(resp.Body, buf)
		if err != nil {
			first <- "error: " + err.Error()
			return
		}
		first <- string(buf)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()

	select {
	case got := <-first:
		close(release)
		assert.Equal(t, "chunk1", got)
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("first chunk not delivered before the handler finished: Flush did nothing")
	}

	cancel()
	requireStops(t, done)
}

func TestStart_DrainsInFlightRequestOnShutdown(t *testing.T) {
	clearRuntimeEnv(t)
	port := freePort(t)
	t.Setenv("PORT", port)

	entered := make(chan struct{})
	routes := func(router HttpAdapterRouter) error {
		router.GET("/slow", func(h HttpAdapter) error {
			close(entered)
			time.Sleep(500 * time.Millisecond)
			h.JSON(http.StatusOK, map[string]string{"done": "yes"})
			return nil
		})
		return pingRoutes(router)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, err := New(ctx, WithRoutes(routes))
	require.NoError(t, err)
	done := startAndWait(t, svc, port, "/ping")

	type result struct {
		code int
		body string
		err  error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://127.0.0.1:" + port + "/slow")
		if err != nil {
			res <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		res <- result{code: resp.StatusCode, body: string(b)}
	}()

	<-entered
	cancel()

	r := <-res
	require.NoError(t, r.err, "in-flight request must complete during the drain")
	assert.Equal(t, http.StatusOK, r.code)
	assert.Contains(t, r.body, "done")
	requireStops(t, done)
}

func TestStart_VanillaHandlerServesHTTPOutsideLambda(t *testing.T) {
	clearRuntimeEnv(t)
	port := freePort(t)
	t.Setenv("PORT", port)

	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("vanilla"))
	})

	svc, err := New(context.Background(), WithVanillaHandler(h))
	require.NoError(t, err)

	s := svc.(*service)
	require.Len(t, s.cancels, 1, "the vanilla path must own a cancellable service context")

	done := startAndWait(t, svc, port, "/")
	s.cancels[0]()
	requireStops(t, done)
}

const signalChildEnv = "SDK_TEST_SIGNAL_CHILD"

// TestHelperSignalChild is the child process of
// TestServeHTTP_SecondSignalDuringDrainTerminates.
func TestHelperSignalChild(t *testing.T) {
	if os.Getenv(signalChildEnv) != "1" {
		t.Skip("helper process")
	}

	routes := func(router HttpAdapterRouter) error {
		router.GET("/hang", func(h HttpAdapter) error {
			_, _ = os.Stdout.WriteString("IN_HANDLER\n")
			time.Sleep(30 * time.Second)
			return nil
		})
		return pingRoutes(router)
	}

	svc, err := New(context.Background(), WithRoutes(routes))
	if err != nil {
		os.Exit(2)
	}
	_ = svc.Start()
	_, _ = os.Stdout.WriteString("START_RETURNED\n")
	os.Exit(3)
}

func TestServeHTTP_SecondSignalDuringDrainTerminates(t *testing.T) {
	port := freePort(t)

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSignalChild$")
	env := []string{signalChildEnv + "=1", "PORT=" + port}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case lambdaRuntimeAPIEnv, lambdaFunctionNameEnv, "LOCAL_DEBUG", cloudProviderEnv, lambdaRoutingTypeEnv, "API_KEY", "PORT":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	inHandler := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.Contains(sc.Text(), "IN_HANDLER") {
				close(inHandler)
			}
		}
	}()

	require.Eventually(t, func() bool {
		resp, err := http.Get("http://127.0.0.1:" + port + "/ping")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 50*time.Millisecond)

	go func() {
		resp, err := http.Get("http://127.0.0.1:" + port + "/hang")
		if err == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-inHandler:
	case <-time.After(5 * time.Second):
		t.Fatal("child never entered the hanging handler")
	}

	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	time.Sleep(300 * time.Millisecond)
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	select {
	case <-exited:
	case <-time.After(4 * time.Second):
		t.Fatal("second SIGTERM during the drain was swallowed: child still draining")
	}

	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.True(t, ws.Signaled(), "child must die from the second signal, got %v", cmd.ProcessState)
}

func TestNew_ServerHasReadHeaderTimeout(t *testing.T) {
	clearRuntimeEnv(t)

	routed, err := New(context.Background(), WithRoutes(pingRoutes))
	require.NoError(t, err)
	assert.Equal(t, httpReadHeaderTimeout, routed.(*service).server.ReadHeaderTimeout)

	vanilla, err := New(context.Background(), WithVanillaHandler(http.NotFoundHandler()))
	require.NoError(t, err)
	assert.Equal(t, httpReadHeaderTimeout, vanilla.(*service).server.ReadHeaderTimeout)
}
