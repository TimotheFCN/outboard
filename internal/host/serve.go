package host

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

// Serve handles `outboard mac setup|doctor|upgrade|prompts` with the same envelope protocol
// as the other Mac-side ops: hello, one request line, one result line.
func Serve(op string, stdin io.Reader, stdout io.Writer) int {
	out := json.NewEncoder(stdout)
	fail := func(err error) int {
		var pe *proto.Error
		if !errors.As(err, &pe) {
			pe = &proto.Error{Code: proto.ErrInternal, Message: err.Error()}
		}
		out.Encode(proto.Envelope{Error: pe})
		return 1
	}
	root, err := mac.Open(mac.DefaultRootDir())
	if err != nil {
		return fail(err)
	}
	h := root.Hello()
	out.Encode(proto.Envelope{Hello: &h})
	line, _ := bufio.NewReader(stdin).ReadBytes('\n')
	var req proto.Request
	json.Unmarshal(line, &req)
	ctx := context.Background()
	if op == "prompts" {
		var po PromptsOptions
		json.Unmarshal(req.Options, &po)
		rep, err := Prompts(root, po)
		if err != nil {
			return fail(err)
		}
		out.Encode(proto.Envelope{Result: rep})
		return 0
	}
	if op == "upgrade" {
		var uo UpgradeOptions
		json.Unmarshal(req.Options, &uo)
		out.Encode(proto.Envelope{Result: Upgrade(ctx, root, uo)})
		return 0
	}
	var o Options
	if len(req.Options) > 0 {
		json.Unmarshal(req.Options, &o)
	}
	var rep *Report
	if op == "setup" {
		rep = Setup(ctx, root, o)
	} else {
		rep = Doctor(ctx, root, o.Screenshot)
	}
	out.Encode(proto.Envelope{Result: rep})
	return 0
}
