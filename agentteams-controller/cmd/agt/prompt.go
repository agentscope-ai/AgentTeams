package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/spf13/cobra"
)

func promptCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "prompt", Short: "Read or update an Agent workspace prompt"}
	var worker, manager string
	cmd.PersistentFlags().StringVar(&worker, "worker", "", "Worker or Leader resource name")
	cmd.PersistentFlags().StringVar(&manager, "manager", "", "Manager resource name")
	endpoint := func() (string, error) {
		if (worker == "") == (manager == "") {
			return "", fmt.Errorf("specify exactly one of --worker and --manager")
		}
		if worker != "" {
			return "/api/v1/workers/" + url.PathEscape(worker) + "/prompt", nil
		}
		return "/api/v1/managers/" + url.PathEscape(manager) + "/prompt", nil
	}
	var format string
	get := &cobra.Command{
		Use: "get", Short: "Read the prompt and its current revision", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := endpoint()
			if err != nil {
				return err
			}
			if format != "text" && format != "json" {
				return fmt.Errorf("--output must be text or json")
			}
			var prompt agentconfig.UserPrompt
			if err := doPromptRequest(http.MethodGet, path, worker, nil, &prompt); err != nil {
				return err
			}
			if format == "json" {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(prompt)
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "ETag:", prompt.ETag)
			_, err = io.WriteString(cmd.OutOrStdout(), prompt.Content)
			return err
		},
	}
	get.Flags().StringVarP(&format, "output", "o", "text", "Output format (text or json)")
	var file, etag string
	set := &cobra.Command{
		Use: "set", Short: "Save Markdown against the specified revision", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := endpoint()
			if err != nil {
				return err
			}
			if etag == "" {
				return fmt.Errorf("--etag is required")
			}
			input, err := os.Open(file)
			if err != nil {
				return err
			}
			defer input.Close()
			content, err := io.ReadAll(io.LimitReader(input, agentconfig.MaxUserPromptBytes+1))
			if err != nil {
				return err
			}
			if len(content) > agentconfig.MaxUserPromptBytes {
				return fmt.Errorf("prompt exceeds %d bytes", agentconfig.MaxUserPromptBytes)
			}
			if !utf8.Valid(content) {
				return fmt.Errorf("prompt must be valid UTF-8 Markdown")
			}
			write := agentconfig.UserPrompt{Content: string(content), ETag: etag}
			return doPromptRequest(http.MethodPut, path, worker, &write, nil)
		},
	}
	set.Flags().StringVar(&file, "file", "", "Markdown file to upload")
	set.Flags().StringVar(&etag, "etag", "", "ETag returned by prompt get")
	_ = set.MarkFlagRequired("file")
	_ = set.MarkFlagRequired("etag")
	cmd.AddCommand(get, set)
	return cmd
}

func doPromptRequest(method, path, worker string, prompt *agentconfig.UserPrompt, result any) error {
	client := NewAPIClient()
	var body any
	if prompt != nil {
		body = prompt
	}
	socket := os.Getenv("AGENTTEAMS_PROMPT_ORIGIN_SOCKET")
	if worker == "" || socket == "" {
		return client.DoJSON(method, path, body, result)
	}
	input := agentconfig.PromptOriginRequest{Target: worker, Method: method}
	if prompt != nil {
		input.ETag = prompt.ETag
		input.ContentSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(prompt.Content)))
	}
	proof, err := requestPromptOrigin(socket, input)
	if err != nil {
		return err
	}
	client.HTTPClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	headers := make(http.Header, 1)
	headers.Set(agentconfig.PromptOriginHeader, proof)
	response, err := client.doWithHeaders(method, path, body, headers)
	if err != nil {
		return err
	}
	return decodeJSONResponse(response, result)
}

func requestPromptOrigin(socket string, input agentconfig.PromptOriginRequest) (string, error) {
	const timeout = 2 * time.Second
	conn, err := net.DialTimeout("unix", socket, timeout)
	if err != nil {
		return "", fmt.Errorf("connect to Harness prompt relay: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return "", err
	}
	if err := json.NewEncoder(conn).Encode(input); err != nil {
		return "", fmt.Errorf("request Harness prompt origin: %w", err)
	}
	var proof string
	if err := json.NewDecoder(io.LimitReader(conn, 4098)).Decode(&proof); err != nil {
		return "", fmt.Errorf("read Harness prompt origin: %w", err)
	}
	if proof == "" || len(proof) > 4096 {
		return "", fmt.Errorf("Harness did not provide a valid prompt origin")
	}
	return proof, nil
}
