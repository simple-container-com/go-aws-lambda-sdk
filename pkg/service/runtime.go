package service

import (
	"os"
	"strings"
	"time"

	"github.com/pkg/errors"
)

const (
	lambdaRuntimeAPIEnv   = "AWS_LAMBDA_RUNTIME_API"
	lambdaFunctionNameEnv = "AWS_LAMBDA_FUNCTION_NAME"
	httpShutdownTimeout   = 8 * time.Second
	httpReadHeaderTimeout = 10 * time.Second
	startModeLambda       = startMode("lambda")
	startModeHTTP         = startMode("http")
	startModeLocalDebug   = startMode("local-debug")
	startModeYandex       = startMode("yandex")
)

type startMode string

// IsLambdaRuntime reports whether the AWS Lambda runtime API is available,
// which the Lambda service sets for every function (zip and container image)
// and the runtime interface emulator sets locally.
func IsLambdaRuntime() bool {
	return strings.TrimSpace(os.Getenv(lambdaRuntimeAPIEnv)) != ""
}

func detectStartMode(localDebug bool) (startMode, error) {
	return resolveStartMode(localDebug, IsYandexCloudRuntime(), os.Getenv(lambdaRuntimeAPIEnv), os.Getenv(lambdaFunctionNameEnv))
}

// resolveStartMode picks how Start serves. Outside Lambda (Cloud Run, plain
// containers) the service serves HTTP on $PORT. A process that carries Lambda
// markers but no runtime API is refused rather than turned into an HTTP server
// nobody can reach.
func resolveStartMode(localDebug, yandex bool, runtimeAPI, functionName string) (startMode, error) {
	switch {
	case yandex:
		return startModeYandex, nil
	case localDebug:
		return startModeLocalDebug, nil
	case strings.TrimSpace(runtimeAPI) != "":
		return startModeLambda, nil
	case strings.TrimSpace(functionName) != "":
		return "", errors.Errorf("%s is set but %s is not: refusing to guess between the lambda runtime and an http server", lambdaFunctionNameEnv, lambdaRuntimeAPIEnv)
	default:
		return startModeHTTP, nil
	}
}
