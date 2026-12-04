package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"
)

// Enrollment is what the server hands back for a machine that is about to join.
type Enrollment struct {
	Token      string     `json:"token"`
	InstallCmd string     `json:"install_cmd"`
	UserData   string     `json:"user_data"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

// EnrollOptions are the optional parts of an enrol call.
type EnrollOptions struct {
	Alias   string
	Group   string // node group id or name
	Expires time.Duration
	Proxy   string
}

func (c *client) Enroll(ctx context.Context, opt EnrollOptions) (*Enrollment, error) {
	body := map[string]any{}
	if opt.Alias != "" {
		body["alias"] = opt.Alias
	}
	if opt.Group != "" {
		body["group"] = opt.Group
	}
	if opt.Expires > 0 {
		body["expires_in"] = int64(opt.Expires / time.Second)
	}
	if opt.Proxy != "" {
		body["proxy"] = opt.Proxy
	}
	var res Enrollment
	if err := c.do(ctx, http.MethodPost, "/api/v1/nodes", body, &res); err != nil {
		// A server without this endpoint has no route here, so its 404 carries
		// none of our error codes.
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound && apiErr.Code == "" {
			return nil, errors.New("this server is too old to add nodes from the CLI — upgrade it, or use Add Node in the web UI")
		}
		return nil, err
	}
	return &res, nil
}

// runNodesAdd prints the command that installs the agent on a new machine.
//
// Only the command or script goes to stdout, so it can be redirected into a file
// or captured by `$(...)`; everything said to the person goes to stderr.
func runNodesAdd(c *client, args []string) error {
	fs := flag.NewFlagSet("nodes add", flag.ContinueOnError)
	alias := fs.String("alias", "", "alias for the new node")
	group := fs.String("group", "", "node group to put it in, by name or id")
	expires := fs.Duration("expires", 24*time.Hour, "how long the token can be used; 0 for the server's default")
	proxy := fs.String("proxy", "", "GitHub proxy to download through, e.g. https://gh-proxy.org")
	userData := fs.Bool("user-data", false, "print a cloud-init user-data script instead of a command")
	asJSON := fs.Bool("json", false, "print raw JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q — name the node with --alias", fs.Arg(0))
	}
	// Anything under a second would be sent as 0, which asks for the default.
	if *expires != 0 && *expires < time.Second {
		return errors.New("--expires must be at least 1s, or 0 for the server's default")
	}

	res, err := c.Enroll(context.Background(), EnrollOptions{Alias: *alias, Group: *group, Expires: *expires, Proxy: *proxy})
	if err != nil {
		return err
	}

	switch {
	case *asJSON:
		return printJSON(res)
	case *userData:
		fmt.Print(res.UserData)
	default:
		fmt.Println(res.InstallCmd)
	}
	until := "never expires"
	if res.ExpiresAt != nil {
		until = "expires " + res.ExpiresAt.Local().Format("2006-01-02 15:04 MST")
	}
	fmt.Fprintf(os.Stderr, "The token in it %s. Until then anyone holding it can add machines.\n", until)
	return nil
}
