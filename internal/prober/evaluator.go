package prober

import (
	"fmt"
	"sync"

	"cel.dev/cel-go/cel"
)

const defaultAssertion = "status >= 200 && status < 400"

var sharedCELEnv = sync.OnceValues(newCELEnv)

// assertion pairs an assertion's text with its compiled program, so a failure
// always reports the expression that ran.
type assertion struct {
	text    string
	program cel.Program
}

// assertionSet holds a target's compiled CEL assertions in manifest order.
type assertionSet struct {
	assertions []assertion
}

// newCELEnv declares the variables an assertion can read.
func newCELEnv() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("status", cel.IntType),
		cel.Variable("body", cel.StringType),
		cel.Variable("latency_ms", cel.IntType),
		cel.Variable("ssl_days_left", cel.IntType),
		cel.Variable("ssl_issuer", cel.StringType),
		cel.Variable("ssl_subject", cel.StringType),
		cel.Variable("ssl_dns_names", cel.StringType),
		cel.Variable("headers", cel.MapType(cel.StringType, cel.StringType)),
	)
}

// compileAssertions compiles a target's CEL assertions, defaulting to
// defaultAssertion when none are configured.
func compileAssertions(targetName string, exprs []string) (assertionSet, error) {
	env, err := sharedCELEnv()
	if err != nil {
		return assertionSet{}, fmt.Errorf("failed to build restricted CEL env: %w", err)
	}

	if len(exprs) == 0 {
		exprs = []string{defaultAssertion}
	}

	compiled := make([]assertion, 0, len(exprs))
	for _, expr := range exprs {
		ast, iss := env.Compile(expr)
		if iss.Err() != nil {
			return assertionSet{}, fmt.Errorf("compile assertions: target %q failed compiling assertion %q: %v", targetName, expr, iss.Err())
		}
		// A dynamic output passes here; evaluate checks its value at run time.
		if out := ast.OutputType(); !out.IsExactType(cel.BoolType) && !out.IsExactType(cel.DynType) {
			return assertionSet{}, fmt.Errorf("compile assertions: target %q assertion %q must return a boolean", targetName, expr)
		}

		prog, err := env.Program(ast)
		if err != nil {
			return assertionSet{}, fmt.Errorf("compile assertions: target %q failed compiling assertion %q: %w", targetName, expr, err)
		}
		compiled = append(compiled, assertion{text: expr, program: prog})
	}

	return assertionSet{assertions: compiled}, nil
}

// evaluate runs the compiled assertions in order against res. It returns
// true and an empty string when every assertion passes, or false and the
// failing assertion text on the first false result, runtime error, or
// non-boolean dynamic value.
func (s assertionSet) evaluate(res Result) (bool, string) {
	input := map[string]any{
		"status":        int64(res.Status),
		"body":          res.Body,
		"latency_ms":    res.LatencyMS,
		"ssl_days_left": int64(res.SSLDaysLeft),
		"ssl_issuer":    res.SSLIssuer,
		"ssl_subject":   res.SSLSubject,
		"ssl_dns_names": res.SSLDNSNames,
		"headers":       res.Headers,
	}

	for _, a := range s.assertions {
		out, _, err := a.program.Eval(input)
		if err != nil {
			return false, a.text
		}

		boolVal, ok := out.Value().(bool)
		if !ok || !boolVal {
			return false, a.text
		}
	}

	return true, ""
}
