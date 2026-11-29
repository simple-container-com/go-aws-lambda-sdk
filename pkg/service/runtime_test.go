package service

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveStartMode(t *testing.T) {
	cases := []struct {
		name         string
		localDebug   bool
		yandex       bool
		runtimeAPI   string
		functionName string
		want         startMode
		wantErr      bool
	}{
		{name: "lambda runtime", runtimeAPI: "127.0.0.1:9001", functionName: "fn", want: startModeLambda},
		{name: "cloud run or plain container", want: startModeHTTP},
		{name: "whitespace runtime api is not lambda", runtimeAPI: "  ", want: startModeHTTP},
		{name: "local debug wins over lambda", localDebug: true, runtimeAPI: "127.0.0.1:9001", want: startModeLocalDebug},
		{name: "yandex wins", yandex: true, runtimeAPI: "127.0.0.1:9001", localDebug: true, want: startModeYandex},
		{name: "lambda markers without runtime api", functionName: "fn", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStartMode(tc.localDebug, tc.yandex, tc.runtimeAPI, tc.functionName)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func clearRuntimeEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{lambdaRuntimeAPIEnv, lambdaFunctionNameEnv, "LOCAL_DEBUG", cloudProviderEnv, lambdaRoutingTypeEnv, "API_KEY", "PORT", "SIMPLE_CONTAINER_AWS_LAMBDA_INVOKE_MODE"} {
		t.Setenv(k, "")
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(t, err)
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

func pingRoutes(router HttpAdapterRouter) error {
	router.GET("/ping", func(h HttpAdapter) error {
		h.JSON(http.StatusOK, map[string]string{"pong": "yes"})
		return nil
	})
	return nil
}

func TestStart_ServesHTTPOutsideLambda(t *testing.T) {
	clearRuntimeEnv(t)
	port := freePort(t)
	t.Setenv("PORT", port)
	t.Setenv("K_SERVICE", "sc-observatory")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, err := New(ctx, WithRoutes(pingRoutes))
	require.NoError(t, err, "no routing type outside lambda must not fail New")

	done := make(chan error, 1)
	go func() { done <- svc.Start() }()

	var body string
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			require.NoError(t, err, "Start exited early")
			require.FailNow(t, "Start exited early")
		default:
		}
		resp, err := http.Get("http://127.0.0.1:" + port + "/ping")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		body = string(b)
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond)
	assert.Contains(t, body, "pong")

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(httpShutdownTimeout + 2*time.Second):
		t.Fatal("Start did not return after context cancel")
	}
	_, err = http.Get("http://127.0.0.1:" + port + "/ping")
	assert.Error(t, err, "server must be stopped after shutdown")
}

func TestStart_RefusesLambdaMarkersWithoutRuntimeAPI(t *testing.T) {
	clearRuntimeEnv(t)
	port := freePort(t)
	t.Setenv("PORT", port)
	t.Setenv(lambdaFunctionNameEnv, "misconfigured")

	svc, err := New(context.Background(), WithRoutes(pingRoutes))
	require.NoError(t, err)
	require.Error(t, svc.Start())
	_, err = http.Get("http://127.0.0.1:" + port + "/ping")
	assert.Error(t, err, "nothing may listen when start is refused")
}

func TestNew_LambdaRuntimeStillRequiresRoutingType(t *testing.T) {
	clearRuntimeEnv(t)
	t.Setenv(lambdaRuntimeAPIEnv, "127.0.0.1:9001")
	_, err := New(context.Background(), WithRoutes(pingRoutes))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unknown routing type")
}
