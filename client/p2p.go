// p2p.go — the libp2p transport: the node's keypair identity + an always-open
// stream to the cloud router. Tasks pushed by the backend land here instantly,
// and — when the task asks for it — engine output streams back up the same
// connection event by event (thinking, tokens, tool calls, result). The DDB
// heartbeat mailbox stays as the ledger + fallback path for batch tasks.
//
// The node's "URL" is its peer ID — an Ed25519 public-key hash, stable across
// restarts (identity.key lives next to the config).

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p"
	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/multiformats/go-multiaddr"
)

const p2pProto = protocol.ID("/ourcompute/relay/1.0.0")

type p2pReg struct {
	NodeID  string        `json:"node_id"`
	Handle  string        `json:"handle"`
	Token   string        `json:"token"`
	Devices []interface{} `json:"devices"`
}

type p2pTask struct {
	Task     string                   `json:"task"`
	Model    string                   `json:"model"`
	Messages []map[string]interface{} `json:"messages,omitempty"`
	Tools    []interface{}            `json:"tools,omitempty"`
	Prompt   string                   `json:"prompt,omitempty"` // batch fallback
	Stream   bool                     `json:"stream,omitempty"`
}

type p2pEvent struct {
	Ack      bool             `json:"ack,omitempty"`
	Type     string           `json:"type,omitempty"` // thinking | token | tool_call | result
	Delta    string           `json:"delta,omitempty"`
	Name     string           `json:"name,omitempty"`
	Args     *json.RawMessage `json:"args,omitempty"`
	Text     string           `json:"text,omitempty"`
	Thinking string           `json:"thinking,omitempty"` // batch results carry it whole
	Tokens   int              `json:"tokens,omitempty"`
	TokS     float64          `json:"tok_s,omitempty"`
	Finish   string           `json:"finish_reason,omitempty"`
	Error    string           `json:"error,omitempty"`
}

func loadOrCreateIdentity() (ic.PrivKey, error) {
	path := filepath.Join(configDir(), "identity.key")
	if b, err := os.ReadFile(path); err == nil {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if err == nil {
			return ic.UnmarshalPrivateKey(raw)
		}
	}
	priv, _, err := ic.GenerateEd25519Key(rand.Reader)
	if err != nil {
		return nil, err
	}
	raw, err := ic.MarshalPrivateKey(priv)
	if err != nil {
		return nil, err
	}
	os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(raw)), 0o600)
	return priv, nil
}

// p2pLoop: if a router is configured, hold the identity + an open stream to it.
func p2pLoop(c *Config) {
	if c.RouterMaddr == "" {
		return
	}
	priv, err := loadOrCreateIdentity()
	if err != nil {
		fmt.Println("p2p identity:", err)
		return
	}
	h, err := libp2p.New(libp2p.Identity(priv))
	if err != nil {
		fmt.Println("p2p host:", err)
		return
	}
	fmt.Printf("p2p: my peer ID %s\n", h.ID())
	ctx := context.Background()
	for {
		if err := p2pSession(ctx, h, c); err != nil {
			fmt.Printf("[%s] p2p: %v — redialing in 10s\n", time.Now().Format("15:04:05"), err)
			time.Sleep(10 * time.Second)
		}
	}
}

func p2pSession(ctx context.Context, h host.Host, c *Config) error {
	ma, err := multiaddr.NewMultiaddr(c.RouterMaddr)
	if err != nil {
		return err
	}
	ra, err := peer.AddrInfoFromP2pAddr(ma)
	if err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := h.Connect(dctx, *ra); err != nil {
		return err
	}
	s, err := h.NewStream(ctx, ra.ID, p2pProto)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(s)
	dec := json.NewDecoder(s)
	if err := enc.Encode(p2pReg{NodeID: c.NodeID, Handle: c.Handle, Token: c.Token,
		Devices: devicesPayload(c, detectGPUs())}); err != nil {
		return err
	}
	fmt.Printf("[%s] p2p: registered with router, listening for tasks\n", time.Now().Format("15:04:05"))
	for {
		var t p2pTask
		if err := dec.Decode(&t); err != nil {
			return err
		}
		go p2pHandleTask(enc, c, t) // one at a time in practice; the router serializes per node
	}
}

func p2pHandleTask(enc *json.Encoder, c *Config, t p2pTask) {
	send := func(ev p2pEvent) { enc.Encode(ev) }
	send(p2pEvent{Ack: true}) // instant-delivery ack
	if !t.Stream {
		// batch over the fast transport — same path as the mailbox. A task
		// carrying multimodal messages (a picture) goes through messages so
		// the vision reader sees it; plain prompts keep the text path.
		var tokens int
		var tokS float64
		var text, thinking string
		var err error
		if len(t.Messages) > 0 {
			tokens, tokS, text, thinking, err = generateMessages(c, t.Model, t.Messages)
		} else {
			tokens, tokS, text, thinking, err = generate(c, t.Model, t.Prompt)
		}
		res := p2pEvent{Type: "result", Text: text, Thinking: thinking, Tokens: tokens, TokS: tokS, Finish: "stop"}
		if err != nil {
			res.Error = err.Error()
		}
		send(res)
		return
	}
	if strings.HasPrefix(t.Model, strataFamily) || strings.HasPrefix(t.Model, qwen4Family) {
		strataStream(c, t, send)
	} else {
		ollamaStream(t, send)
	}
}

// ollamaStream: ollama's /api/generate with stream:true emits NDJSON lines —
// thinking and response arrive as separate fields, tool calls land on the
// final line. We forward each as a typed event.
func ollamaStream(t p2pTask, send func(p2pEvent)) {
	// /api/chat is the messages-native endpoint — the OpenAI-format conversation
	// passes straight through, and thinking/content/tool_calls arrive as
	// separate fields on message.
	msgs := t.Messages
	if len(msgs) == 0 {
		msgs = []map[string]interface{}{{"role": "user", "content": t.Prompt}}
	}
	body := map[string]interface{}{"model": t.Model, "messages": msgs, "stream": true, "keep_alive": "10m"}
	if len(t.Tools) > 0 {
		body["tools"] = t.Tools
	}
	b, _ := json.Marshal(body)
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Post(
		"http://127.0.0.1:11434/api/chat", "application/json", strings.NewReader(string(b)))
	if err != nil {
		send(p2pEvent{Type: "result", Error: err.Error()})
		return
	}
	defer resp.Body.Close()
	var text strings.Builder
	sawToolCall := false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var chunk struct {
			Message struct {
				Content   string `json:"content"`
				Thinking  string `json:"thinking"`
				ToolCalls []struct {
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			Done          bool    `json:"done"`
			DoneReason    string  `json:"done_reason"`
			EvalCount     int     `json:"eval_count"`
			EvalDurationN float64 `json:"eval_duration_ns"`
		}
		if json.Unmarshal(line, &chunk) != nil {
			continue
		}
		if chunk.Message.Thinking != "" {
			send(p2pEvent{Type: "thinking", Delta: chunk.Message.Thinking})
		}
		if chunk.Message.Content != "" {
			text.WriteString(chunk.Message.Content)
			send(p2pEvent{Type: "token", Delta: chunk.Message.Content})
		}
		// ollama streams tool_calls on a done:false chunk, then closes with an
		// empty done:true one — emit them as they land, not only on the last line
		for _, tc := range chunk.Message.ToolCalls {
			args := tc.Function.Arguments
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			send(p2pEvent{Type: "tool_call", Name: tc.Function.Name, Args: &args})
			sawToolCall = true
		}
		if chunk.Done {
			res := p2pEvent{Type: "result", Text: text.String(), Tokens: chunk.EvalCount, Finish: chunk.DoneReason}
			if chunk.EvalDurationN > 0 {
				res.TokS = float64(chunk.EvalCount) / (chunk.EvalDurationN / 1e9)
			}
			if res.Finish == "" {
				res.Finish = "stop"
			}
			if sawToolCall {
				res.Finish = "tool_calls"
			}
			send(res)
			return
		}
	}
	send(p2pEvent{Type: "result", Text: text.String(), Error: "stream ended early"})
}

// strataStream: llama.cpp's /v1/chat/completions with stream:true emits SSE —
// reasoning_content and content arrive as deltas, tool calls in fragments we
// accumulate and emit whole before the result.
func strataStream(c *Config, t p2pTask, send func(p2pEvent)) {
	body := map[string]interface{}{"model": "strata", "messages": t.Messages, "stream": true}
	if len(t.Tools) > 0 {
		body["tools"] = t.Tools
	}
	b, _ := json.Marshal(body)
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Post(
		"http://127.0.0.1:"+strconv.Itoa(serveForModel(c, t.Model))+"/v1/chat/completions", "application/json",
		strings.NewReader(string(b)))
	if err != nil {
		send(p2pEvent{Type: "result", Error: err.Error()})
		return
	}
	defer resp.Body.Close()
	type accTool struct {
		name string
		args strings.Builder
	}
	tools := map[int]*accTool{}
	var text strings.Builder
	var usage struct {
		CompletionTokens int `json:"completion_tokens"`
	}
	finish := "stop"
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !strings.HasPrefix(string(line), "data: ") {
			continue
		}
		payload := string(line[6:])
		if payload == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					ReasoningContent string `json:"reasoning_content"`
					Content          string `json:"content"`
					ToolCalls        []struct {
						Index    int `json:"index"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(payload), &chunk) != nil || len(chunk.Choices) == 0 {
			if chunk.Usage != nil {
				usage.CompletionTokens = chunk.Usage.CompletionTokens
			}
			continue
		}
		d := chunk.Choices[0].Delta
		if d.ReasoningContent != "" {
			send(p2pEvent{Type: "thinking", Delta: d.ReasoningContent})
		}
		if d.Content != "" {
			text.WriteString(d.Content)
			send(p2pEvent{Type: "token", Delta: d.Content})
		}
		for _, tc := range d.ToolCalls {
			at := tools[tc.Index]
			if at == nil {
				at = &accTool{}
				tools[tc.Index] = at
			}
			if tc.Function.Name != "" {
				at.name = tc.Function.Name
			}
			at.args.WriteString(tc.Function.Arguments)
		}
		if chunk.Choices[0].FinishReason != nil && *chunk.Choices[0].FinishReason != "" {
			finish = *chunk.Choices[0].FinishReason
		}
	}
	if err := sc.Err(); err != nil && err != io.EOF {
		send(p2pEvent{Type: "result", Error: err.Error()})
		return
	}
	for i := 0; i < len(tools); i++ {
		at, ok := tools[i]
		if !ok {
			continue
		}
		args := json.RawMessage(at.args.String())
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		send(p2pEvent{Type: "tool_call", Name: at.name, Args: &args})
	}
	send(p2pEvent{Type: "result", Text: text.String(), Tokens: usage.CompletionTokens, Finish: finish})
}
