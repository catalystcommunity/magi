package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/primitives/execution/egressenv"
	"github.com/catalystcommunity/magi/primitives/execution/envd"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
)

// The egress proxy route of a sandbox: a command in the sandbox connects
// to sandbox.ProxyAddr, envd copies the connection to the proxy socket,
// and the runner sends it through GET /runner/egress on Magi to the egress
// proxy. The runner machine connects only to Magi.

// egressAccess is the proxy user of an environment. It is kept next to
// the environment, out of the sandbox, so that a restarted runner can
// serve the environment again.
type egressAccess struct {
	Environment string            `json:"environment"`
	Credential  string            `json:"credential"`
	Env         map[string]string `json:"env,omitempty"`
}

func (r *Runner) accessFile(id string) string {
	return filepath.Join(r.Boxes.Dir(id), "egress-access.json")
}

// egressProxy asks Magi how the sandbox of the step reaches the egress
// proxy. nil means that the sandbox uses the host network. That occurs
// only when sandbox.allow_host_network is set: Magi has no egress proxy
// for runners, or this sandbox kind cannot isolate the network. Without
// the setting the step fails before a sandbox starts (fail closed), so
// that a missing proxy does not give a task the network of the runner
// machine with no sign.
func (r *Runner) egressProxy(ctx context.Context, st magiapi.RunnerStep) (*magiapi.RunnerEgressProxy, error) {
	// An error is an error, also a 404: a sandbox must not get the host
	// network because Magi or a gateway did not answer well for a moment.
	res, err := r.Magi.EgressAccess(ctx, st)
	if err != nil {
		return nil, fmt.Errorf("egress access: %w", err)
	}
	allow := r.Cfg.Sandbox.AllowHostNetwork
	if res.Proxy == nil {
		if !allow {
			return nil, hostNetworkRefusal("Magi has no egress proxy for runners", "Set MAGI_EGRESS_PROXY on Magi")
		}
		return nil, nil
	}
	if !r.Boxes.CanProxy() {
		if !allow {
			return nil, hostNetworkRefusal("this sandbox kind (Seatbelt) shares the network of the runner machine and cannot use the egress proxy", "Use a task VM (sandbox.vm)")
		}
		r.Log.Warn("this sandbox kind shares the host network; the egress proxy is not used")
		return nil, nil
	}
	return res.Proxy, nil
}

// hostNetworkRefusal is the error of a sandbox that would get the host
// network, in the form of record 0005: what did not occur (why), the
// rule, and what to do next (fix, or the setting).
func hostNetworkRefusal(why, fix string) error {
	return fmt.Errorf("the sandbox did not start: %s. A sandbox gets the network of the runner machine only when the runner configuration permits it. %s, or set sandbox.allow_host_network to true in the runner configuration", why, fix)
}

// startBox starts the sandbox of env, with the egress proxy when p is set.
func (r *Runner) startBox(env, token string, p *magiapi.RunnerEgressProxy) error {
	if p == nil {
		return r.Boxes.Start(env, token, r.sandboxEnv(), nil)
	}
	sp := &sandbox.Proxy{CA: p.Ca}
	if p.SshKnownHosts != nil {
		sp.SSHKnownHosts = []byte(*p.SshKnownHosts + "\n")
	}
	if err := r.Boxes.Start(env, token, r.proxyEnv(p.Environment, p.Credential, p.Env), sp); err != nil {
		return err
	}
	b, _ := json.Marshal(egressAccess{Environment: p.Environment, Credential: p.Credential, Env: p.Env})
	if err := os.WriteFile(r.accessFile(env), b, 0o600); err != nil {
		return err
	}
	return r.serveProxy(env)
}

// proxyEnv: extra are the placeholder variables of the run (the proxy
// puts the secret in place of a placeholder only for the permitted hosts).
func (r *Runner) proxyEnv(env, credential string, extra map[string]string) map[string]string {
	all := r.sandboxEnv()
	for k, v := range extra {
		all[k] = v
	}
	for k, v := range egressenv.Vars(egressenv.URL(sandbox.ProxyAddr, env, credential), r.Boxes.ProxyCA()) {
		all[k] = v
	}
	return all
}

// resumeBox starts envd again in an existing environment, and its proxy.
func (r *Runner) resumeBox(id string) error {
	if !r.Boxes.Proxied(id) {
		return r.Boxes.Resume(id, r.sandboxEnv())
	}
	b, err := os.ReadFile(r.accessFile(id))
	if err != nil {
		return err
	}
	var a egressAccess
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	if err := r.serveProxy(id); err != nil {
		return err
	}
	return r.Boxes.Resume(id, r.proxyEnv(a.Environment, a.Credential, a.Env))
}

// serveProxy serves the proxy socket of an environment until removeBox.
func (r *Runner) serveProxy(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.proxies[id] != nil {
		return nil
	}
	ln, err := r.Boxes.ListenProxy(id)
	if err != nil {
		return err
	}
	if r.proxies == nil {
		r.proxies = map[string]net.Listener{}
	}
	r.proxies[id] = ln
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := r.dialEgress(context.Background())
				if err != nil {
					r.Log.Warn("egress tunnel", "env", id, "err", err)
					return
				}
				defer up.Close()
				envd.Splice(c, up)
			}()
		}
	}()
	return nil
}

// removeBox stops the proxy of an environment and removes it.
func (r *Runner) removeBox(id string) error {
	r.mu.Lock()
	if ln := r.proxies[id]; ln != nil {
		ln.Close()
		delete(r.proxies, id)
	}
	delete(r.browserTrees, id)
	r.mu.Unlock()
	return r.Boxes.Remove(id)
}

// dialEgress opens a tunnel to the egress proxy: an HTTP/1.1 upgrade on
// GET /runner/egress with the runner token. The upgrade has the form of a
// WebSocket upgrade, so that HTTP gateways pass it; after the 101 answer
// the connection carries the proxy protocol, not WebSocket frames.
func (r *Runner) dialEgress(ctx context.Context) (net.Conn, error) {
	return r.dialMagi(ctx, "/runner/egress")
}

// dialMagi opens an HTTP upgrade to path on Magi with the runner token.
func (r *Runner) dialMagi(ctx context.Context, path string) (net.Conn, error) {
	if r.Tokens == nil {
		return nil, errors.New("the runner has no token")
	}
	tok, err := r.Tokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	return envd.DialUpgrade(ctx, r.Cfg.Server, path, tok)
}
