// Package shapes holds the tests of the installation shapes (record 0085). tools/scripts/conformance-shapes.sh builds what they start and
// runs them. It is the repository's own tooling: not a library, never released.
//
// One small program made of atoom's parts (tools/interop/example), the same executable each time, does the same work as one program alone, on
// one machine, on three boards, in two containers and as an AWS Lambda function; only its configuration differs. In each shape a part of the
// installation is then killed, and what was acknowledged has to be there.
//
// And every program that atoom releases as a Lambda extension starts the way Lambda starts it (record 0038): by its file name, with no
// argument, beside a stand-in of the Extensions API.
//
// What these tests cannot show: the three boards are three sets of processes on one machine, with no network between them; the containers run
// under the rules of a restricted pod, with no Kubernetes; and Lambda is a stand-in of its APIs with a system call filter that refuses what
// Lambda refuses, without its kernel, its limits and its clock.
package shapes
