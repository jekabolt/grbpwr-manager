// lekalo-mcp is a local MCP server (stdio) that lets Claude work with a lekalo team's task boards
// and attach files to tasks, acting as the account signed in with `lekalo-mcp login`.
//
//	lekalo-mcp login    sign in once (password is typed, never stored; the session token goes to Keychain)
//	lekalo-mcp logout   end that session and forget it
//	lekalo-mcp status   show which account/team is connected
//	lekalo-mcp          run the MCP server on stdin/stdout (Claude Code starts it)
//
// Env: LEKALO_API (default https://api.beta.lekalo.studio), LEKALO_TEAM (default grbpwr).
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"
)

const version = "0.1.0"

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func main() {
	c := newClient(env("LEKALO_API", "https://api.beta.lekalo.studio"), env("LEKALO_TEAM", "grbpwr"))
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	ctx := context.Background()
	switch cmd {
	case "":
		serve(ctx, c)
	case "login":
		if err := login(ctx, c); err != nil {
			fmt.Fprintln(os.Stderr, "login failed:", err)
			os.Exit(1)
		}
	case "logout":
		root, err := keychainGet(c.api)
		if err != nil {
			fmt.Println("not signed in")
			return
		}
		if err := c.signOut(ctx, root); err != nil {
			fmt.Fprintln(os.Stderr, "sign-out on the server failed (forgetting locally anyway):", err)
		}
		_ = keychainDelete(c.api)
		fmt.Println("signed out")
	case "check-ticket":
		if len(os.Args) != 3 || !tickerRe.MatchString(os.Args[2]) || c.checkTicket(ctx, os.Args[2]) != nil {
			fmt.Fprintln(os.Stderr, "ticket not verified")
			os.Exit(1)
		}
		fmt.Println("verified")
	case "status":
		status(ctx, c)
	default:
		fmt.Fprintln(os.Stderr, "usage: lekalo-mcp [login|logout|status|check-ticket TICKER]")
		os.Exit(2)
	}
}

func serve(ctx context.Context, c *client) {
	s := mcp.NewServer(&mcp.Implementation{Name: "lekalo", Version: version}, &mcp.ServerOptions{
		Instructions: "Tasks and files of the lekalo team «" + c.team + "» (" + c.api + "). " +
			"Boards are addressed by name or id, tasks by number or ticker. Columns: backlog, todo, in_progress, review, done. " +
			"Writes act as the signed-in account and are visible to the whole team.",
	})
	register(s, c)
	if err := s.Run(ctx, &mcp.StdioTransport{}); err != nil {
		log.Printf("lekalo-mcp: %v", err)
	}
}

func login(ctx context.Context, c *client) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return fmt.Errorf("run it in a terminal: the password is typed by hand")
	}
	fmt.Printf("lekalo %s, team %s\n", c.api, c.team)
	fmt.Print("email or handle: ")
	loginName, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return err
	}
	fmt.Print("password: ")
	pw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return err
	}
	tok, err := c.signIn(ctx, strings.TrimSpace(loginName), string(pw))
	if err != nil {
		return err
	}
	if err := keychainSet(c.api, tok); err != nil {
		return err
	}
	fmt.Println("signed in; the session lives 30 days and can be ended in the profile's sessions or with `lekalo-mcp logout`")
	return nil
}

func status(ctx context.Context, c *client) {
	fmt.Printf("api %s · team %s\n", c.api, c.team)
	root, err := keychainGet(c.api)
	if err != nil {
		fmt.Println("not signed in: run `lekalo-mcp login`")
		os.Exit(1)
	}
	if exp := jwtExpiry(root); !exp.IsZero() {
		fmt.Printf("session until %s\n", exp.Local().Format("2006-01-02 15:04"))
	}
	tok, err := c.teamToken(ctx, false)
	if err != nil {
		fmt.Println("session not usable:", err)
		os.Exit(1)
	}
	fmt.Printf("connected as %s\n", jwtSubject(tok))
}

func jwtSubject(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return "?"
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "?"
	}
	var c map[string]any
	_ = json.Unmarshal(b, &c)
	for _, k := range []string{"handle", "username", "sub"} {
		if s, ok := c[k].(string); ok && s != "" {
			return s
		}
	}
	return "?"
}
