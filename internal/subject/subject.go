// Package subject builds and parses the NATS subjects, stream names and
// account names that encode where an event belongs.
//
//	fb.{project}.{env}.db.{database}.doc.{collection}.{docId}[.{collection}.{docId}...]
//	fb.{project}.{env}.bucket.{bucket}.obj.{segment}[.{segment}...]
//	fb.{project}.{env}.auth.user.{uid}
//	fb.{project}.{env}.auth.link.{issuer}.{sub}
//	fb.{project}.{env}.topic.{name}
//
// Because paths become subject tokens, wildcard subscriptions express path
// patterns directly: a trigger on posts/{id}/comments/{cid} subscribes to
// ...doc.posts.*.comments.*. See docs/events.md.
package subject

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Root is the first token of every Flyerbase subject.
const Root = "fb"

// ErrInvalid wraps every error from this package.
var ErrInvalid = errors.New("invalid subject")

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Scope is one database in one project environment.
type Scope struct {
	Project  string
	Env      string
	Database string
}

func (s Scope) validate() error {
	for _, n := range []struct{ what, v string }{{"project", s.Project}, {"env", s.Env}, {"database", s.Database}} {
		if !nameRE.MatchString(n.v) {
			return fmt.Errorf("%w: %s %q must be lowercase letters, digits and dashes", ErrInvalid, n.what, n.v)
		}
	}
	return nil
}

func (s Scope) envPrefix() string { return Root + "." + s.Project + "." + s.Env }

// Prefix is the subject prefix for every document in the database.
func (s Scope) Prefix() string { return s.envPrefix() + ".db." + s.Database + ".doc" }

// ReadCheckPrefix is the subject prefix for transaction read checks: small
// messages in a database's commit log that assert another subject's last
// sequence, so a transaction commits only if what it read is unchanged.
// Consumers of documents never see them.
func (s Scope) ReadCheckPrefix() string { return s.envPrefix() + ".db." + s.Database + ".readcheck" }

// Hold is where a writer of the database's commit log asks the others to wait
// for a moment (commitlog.Log.Hold). No stream keeps these messages.
func (s Scope) Hold() string { return s.envPrefix() + ".db." + s.Database + ".hold" }

// RestoredMark is the subject of the message that ends a restored commit log
// (archive.Restore), given the database's or shard's document prefix. It is
// under that prefix and names no document.
func RestoredMark(prefix string) string { return prefix + ".restored" }

// IsRestoredMark reports whether subj is a RestoredMark, which nothing that
// follows documents has a use for.
func IsRestoredMark(subj string) bool {
	if !strings.HasSuffix(subj, ".doc.restored") {
		return false
	}
	_, _, err := ParseDocument(subj)
	return err != nil // or it is the document doc/restored
}

// Escape turns an arbitrary path segment into a valid NATS token. Letters,
// digits, '-' and '_' pass through; every other byte, including '~', becomes
// ~XX in upper-case hex. The mapping is reversible and stable, so a subject
// is the same for the same path forever.
func Escape(seg string) string {
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "~%02X", c)
		}
	}
	return b.String()
}

// Unescape reverses Escape.
func Unescape(tok string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(tok); i++ {
		if tok[i] != '~' {
			b.WriteByte(tok[i])
			continue
		}
		if i+2 >= len(tok) {
			return "", fmt.Errorf("%w: truncated escape in %q", ErrInvalid, tok)
		}
		var c byte
		if _, err := fmt.Sscanf(tok[i+1:i+3], "%02X", &c); err != nil {
			return "", fmt.Errorf("%w: bad escape in %q", ErrInvalid, tok)
		}
		b.WriteByte(c)
		i += 2
	}
	return b.String(), nil
}

func splitPath(path string) []string {
	return strings.Split(strings.Trim(path, "/"), "/")
}

// Document returns the subject for a document path such as
// "posts/p1/comments/c1". Paths alternate collection and document id.
func (s Scope) Document(path string) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	segs := splitPath(path)
	if len(segs)%2 != 0 || segs[0] == "" {
		return "", fmt.Errorf("%w: %q is not a document path (collection/id pairs)", ErrInvalid, path)
	}
	toks := make([]string, len(segs))
	for i, seg := range segs {
		if seg == "" {
			return "", fmt.Errorf("%w: empty segment in %q", ErrInvalid, path)
		}
		toks[i] = Escape(seg)
	}
	return s.Prefix() + "." + strings.Join(toks, "."), nil
}

// ParseDocument splits a document subject back into its scope and path.
// It accepts sharded subjects too and drops the shard (ParseShardDocument).
func ParseDocument(subj string) (Scope, string, error) {
	s, _, path, err := ParseShardDocument(subj)
	return s, path, err
}

func parseDocument(subj string) (Scope, string, error) {
	t := strings.Split(subj, ".")
	if len(t) < 8 || t[0] != Root || t[3] != "db" || t[5] != "doc" || (len(t)-6)%2 != 0 {
		return Scope{}, "", fmt.Errorf("%w: %q is not a document subject", ErrInvalid, subj)
	}
	segs := make([]string, 0, len(t)-6)
	for _, tok := range t[6:] {
		seg, err := Unescape(tok)
		if err != nil {
			return Scope{}, "", err
		}
		segs = append(segs, seg)
	}
	return Scope{Project: t[1], Env: t[2], Database: t[4]}, strings.Join(segs, "/"), nil
}

// DocumentPattern is DocumentFilter for a pattern that a subject filter can
// say: it refuses one such as users/{uid=a*}.
func (s Scope) DocumentPattern(pattern string) (string, error) {
	filter, glob, err := s.DocumentFilter(pattern)
	if err == nil && glob != "" {
		return "", fmt.Errorf("%w: %q: here a segment is a name, {name} or, as the last one, {name=**}", ErrInvalid, pattern)
	}
	return filter, err
}

// DocumentFilter turns a path pattern of a trigger or listener into a subject
// filter. "{name}" matches one segment, "{name=**}" any number of them (at
// the end at least one), "{name=a*}" those that fit, and literal segments
// are escaped. The braces and the name can be left out. These are Eventarc's
// path patterns, which Firebase's functions have.
//
//	posts/{id}                 -> ...doc.posts.*
//	posts/{id}/comments/{cid}  -> ...doc.posts.*.comments.*
//	posts/{rest=**}            -> ...doc.posts.>
//
// A subject filter can't say everything that a pattern can. If it matches more,
// glob is what a path has to fit as well (PathMatcher), else it is empty.
//
//	users/{uid=a*}             -> ...doc.users.*, users/a*
//	{path=**}/comments/{cid}   -> ...doc.>, **/comments/*
func (s Scope) DocumentFilter(pattern string) (filter, glob string, err error) {
	if err := s.validate(); err != nil {
		return "", "", err
	}
	segs := splitPath(pattern)
	var toks []string
	exact, open := true, false // whether toks say it all, and end with ">"
	for i, seg := range segs {
		expr := seg
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			name, e, ok := strings.Cut(seg[1:len(seg)-1], "=")
			if expr = e; !ok {
				expr = "*"
			} else if name == "" {
				return "", "", fmt.Errorf("%w: %q in %q has no name", ErrInvalid, seg, pattern)
			}
			if strings.ContainsAny(name, "{}") {
				return "", "", fmt.Errorf("%w: bad segment %q in %q", ErrInvalid, seg, pattern)
			}
		}
		segs[i] = expr
		tok := ""
		switch {
		case expr == "" || strings.ContainsAny(expr, "{}"):
			return "", "", fmt.Errorf("%w: bad segment %q in %q", ErrInvalid, seg, pattern)
		case expr == "**":
			if open {
				return "", "", fmt.Errorf("%w: %q has more than one **", ErrInvalid, pattern)
			}
			tok, exact = ">", exact && i == len(segs)-1
		case strings.Count(expr, "*") > 1:
			return "", "", fmt.Errorf("%w: %q in %q has more than one *", ErrInvalid, seg, pattern)
		case expr == "*":
			tok = "*"
		case strings.Contains(expr, "*"):
			tok, exact = "*", false
		default:
			tok = Escape(expr)
		}
		if !open {
			toks = append(toks, tok)
		}
		open = open || tok == ">"
	}
	if !exact {
		glob = strings.Join(segs, "/")
	}
	return s.Prefix() + "." + strings.Join(toks, "."), glob, nil
}

// PathMatcher says of document paths whether they fit a glob of
// DocumentFilter: * is any part of a segment, ** any number of segments.
func PathMatcher(glob string) func(path string) bool {
	segs := splitPath(glob)
	fits := func(segs, path []string) bool {
		for i, seg := range segs {
			before, after, star := strings.Cut(seg, "*")
			if !star && path[i] != seg || star && (len(path[i]) < len(before)+len(after) ||
				!strings.HasPrefix(path[i], before) || !strings.HasSuffix(path[i], after)) {
				return false
			}
		}
		return true
	}
	rest := slices.Index(segs, "**")
	return func(path string) bool {
		p := splitPath(path)
		if rest < 0 {
			return len(p) == len(segs) && fits(segs, p)
		}
		tail := segs[rest+1:]
		return len(p) >= len(segs)-1 && fits(segs[:rest], p) && fits(tail, p[len(p)-len(tail):])
	}
}

// Object returns the subject for an object in a bucket. Each path segment is
// a token, so storage triggers can match prefixes such as flyers/**.
func Object(project, env, bucket, name string) (string, error) {
	if err := (Scope{project, env, "x"}).validate(); err != nil {
		return "", err
	}
	if !nameRE.MatchString(bucket) {
		return "", fmt.Errorf("%w: bucket %q", ErrInvalid, bucket)
	}
	segs := splitPath(name)
	for i, seg := range segs {
		if seg == "" {
			return "", fmt.Errorf("%w: empty segment in object %q", ErrInvalid, name)
		}
		segs[i] = Escape(seg)
	}
	return fmt.Sprintf("%s.%s.%s.bucket.%s.obj.%s", Root, project, env, bucket, strings.Join(segs, ".")), nil
}

// AuthUser returns the subject for identity events about one user.
func AuthUser(project, env, uid string) string {
	return fmt.Sprintf("%s.%s.%s.auth.user.%s", Root, project, env, Escape(uid))
}

// AuthUsers matches the identity subjects of every user in an environment.
func AuthUsers(project, env string) string {
	return fmt.Sprintf("%s.%s.%s.auth.user.>", Root, project, env)
}

// AuthAgents returns the subject of where one user's own agents are signed in.
func AuthAgents(project, env, uid string) string {
	return fmt.Sprintf("%s.%s.%s.auth.agents.%s", Root, project, env, Escape(uid))
}

// AuthAgentsAll matches those subjects of every user in an environment.
func AuthAgentsAll(project, env string) string {
	return fmt.Sprintf("%s.%s.%s.auth.agents.>", Root, project, env)
}

// AuthSignIns returns the subject of one user's latest sign-ins.
func AuthSignIns(project, env, uid string) string {
	return fmt.Sprintf("%s.%s.%s.auth.signins.%s", Root, project, env, Escape(uid))
}

// AuthLink returns the subject that records which user an upstream identity
// (issuer and subject of an identity provider or workload token) belongs to.
func AuthLink(project, env, issuer, sub string) string {
	return fmt.Sprintf("%s.%s.%s.auth.link.%s.%s", Root, project, env, Escape(issuer), Escape(sub))
}

// AuthFilter matches every identity subject in an environment.
func AuthFilter(project, env string) string {
	return fmt.Sprintf("%s.%s.%s.auth.>", Root, project, env)
}

// Job returns the subject for the ends of a job's runs. A job's name needs no
// escape.
func Job(project, env, name string) string {
	return fmt.Sprintf("%s.%s.%s.job.%s", Root, project, env, name)
}

// Topic returns the subject for a pub/sub topic.
func Topic(project, env, name string) string {
	return fmt.Sprintf("%s.%s.%s.topic.%s", Root, project, env, Escape(name))
}

// Stream is the JetStream stream that is the commit log for one database.
// Other event families get one stream per project environment (EnvStream).
func (s Scope) Stream() string {
	return streamToken(fmt.Sprintf("FB_%s_%s_DB_%s", s.Project, s.Env, s.Database))
}

// EnvStream is the stream for non-document families (storage, identity,
// topics, agents, approvals) in one project environment.
func EnvStream(project, env, family string) string {
	return streamToken(fmt.Sprintf("FB_%s_%s_%s", project, env, family))
}

// EnvStreams is the start of the names of a project environment's streams.
func EnvStreams(project, env string) string {
	return streamToken(fmt.Sprintf("FB_%s_%s", project, env))
}

func streamToken(s string) string {
	return strings.ToUpper(strings.ReplaceAll(s, "-", "_"))
}

// Account is the NATS account for a project environment. Each project
// environment gets its own account, so tenants are isolated in the backbone.
func Account(project, env string) string { return "fb-" + project + "-" + env }

// Matches reports whether a subject matches a NATS filter with * and >.
// It exists for tests and for in-process routing; the broker does the real
// matching.
func Matches(filter, subj string) bool {
	f := strings.Split(filter, ".")
	t := strings.Split(subj, ".")
	for i, ft := range f {
		if ft == ">" {
			return len(t) > i
		}
		if i >= len(t) || (ft != "*" && ft != t[i]) {
			return false
		}
	}
	return len(f) == len(t)
}

// Relationship returns the subject for relationship tuple events about one
// object, e.g. team:eng -> fb.acme.dev.rel.team.eng. Relationship tuples go
// through the log like any other change, so they replay with the data.
func Relationship(project, env, objectType, objectID string) string {
	return fmt.Sprintf("%s.%s.%s.rel.%s.%s", Root, project, env, Escape(objectType), Escape(objectID))
}

// RelationshipFilter matches every relationship subject in an environment.
func RelationshipFilter(project, env string) string {
	return fmt.Sprintf("%s.%s.%s.rel.>", Root, project, env)
}

// Deploy returns the subject for rollout and revision events of one rollout.
// Its stream is EnvStream(project, env, "DEPLOY").
func Deploy(project, env, rolloutID string) string {
	return fmt.Sprintf("%s.%s.%s.deploy.%s", Root, project, env, Escape(rolloutID))
}

// DeployFilter matches every Deploy subject of one project env.
func DeployFilter(project, env string) string {
	return fmt.Sprintf("%s.%s.%s.deploy.>", Root, project, env)
}

// AgentPrefix is the subject prefix for one agent's events in a project
// environment: sessions, usage and loop detections. The stream is
// EnvStream(project, env, "AGENTS") over fb.{p}.{e}.agent.>.
func AgentPrefix(project, env, agent string) string {
	return fmt.Sprintf("%s.%s.%s.agent.%s", Root, project, env, Escape(agent))
}

// AgentSession is the subject of one agent session's steps.
func AgentSession(project, env, agent, session string) string {
	return AgentPrefix(project, env, agent) + ".session." + Escape(session)
}

// AgentUsage is the subject of the model gateway's usage events for an agent.
func AgentUsage(project, env, agent string) string {
	return AgentPrefix(project, env, agent) + ".usage"
}
