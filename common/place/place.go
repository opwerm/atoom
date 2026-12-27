// Package place tells a main where it was started: as a function of AWS Lambda, as an extension beside one, or anywhere else (record 0085).
// Only a main asks. A driver, a block or a library never does, and never reads these variables (record 0021).
package place

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Place is where a program was started. The zero value is Elsewhere.
type Place int

const (
	// Elsewhere is every place that is not Lambda: a workstation, a server, a container. There the command line says everything.
	Elsewhere Place = iota
	// LambdaFunction is the runtime of a function.
	LambdaFunction
	// LambdaExtension is a program beside a function, started from /opt/extensions.
	LambdaExtension
)

// The variables that Lambda reserves: nobody can set them in the configuration of a function. An empty one counts as not set.
const (
	RuntimeAPIEnv = "AWS_LAMBDA_RUNTIME_API" // the address (host:port) of the APIs, for a function and for an extension
	handlerEnv    = "_HANDLER"
	taskRootEnv   = "LAMBDA_TASK_ROOT"
)

// extensions is the directory that Lambda starts extensions from, and nothing else.
const extensions = "/opt/extensions"

// Here is the place of this process.
func Here() Place { return From(append(os.Args, "")[0], os.Getenv) }

// From is Here over another program name (the first word of the command line) and another reader of variables. On Lambda a program started
// from the directory of the extensions is one, whatever the variables say: AWS's base images set LAMBDA_TASK_ROOT for every process. A
// function is known by one of two variables, because a function from another image may lack LAMBDA_TASK_ROOT.
func From(program string, getenv func(string) string) Place {
	switch {
	case getenv(RuntimeAPIEnv) == "":
		return Elsewhere
	case filepath.Dir(program) == extensions:
		return LambdaExtension
	case getenv(handlerEnv) != "" || getenv(taskRootEnv) != "":
		return LambdaFunction
	default:
		return LambdaExtension
	}
}

// Lambda says whether the place is on AWS Lambda.
func (p Place) Lambda() bool { return p == LambdaFunction || p == LambdaExtension }

func (p Place) String() string {
	switch p {
	case LambdaFunction:
		return "lambda-function"
	case LambdaExtension:
		return "lambda-extension"
	default:
		return "elsewhere"
	}
}

// Args are the arguments of a main, without its name. Lambda gives none, so a program that was started there without any takes them from
// the environment variable that the main names, a JSON array of strings. Arguments win, and in every other place the variable is not read.
// It holds no secret: the console shows it, and every extension can read it.
func Args(argv []string, variable string) ([]string, error) {
	if len(argv) > 1 || !Here().Lambda() {
		return argv[min(1, len(argv)):], nil
	}
	return ParseArgs(variable, os.Getenv(variable))
}

// ParseArgs reads the value of the variable: a JSON array of strings, or nothing. An error names the variable and not its value.
func ParseArgs(variable, value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var items []*string
	if err := json.Unmarshal([]byte(value), &items); err != nil || items == nil {
		return nil, fmt.Errorf("%s is not a JSON array of strings", variable)
	}
	args := make([]string, 0, len(items))
	for _, s := range items {
		if s == nil {
			return nil, fmt.Errorf("%s is not a JSON array of strings", variable)
		}
		args = append(args, *s)
	}
	return args, nil
}
