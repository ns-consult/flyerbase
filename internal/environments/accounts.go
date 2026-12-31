package environments

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/ns-consult/flyerbase/internal/natsconn"
)

// What the controller writes for NATS and its clients.
const (
	// AccountsConfigMap is in the NATS namespace. It holds the server's accounts
	// under AccountsKey, which nats.conf includes, and each account on its
	// own under {account}.json. It holds public keys only.
	AccountsConfigMap = "flyerbase-nats-accounts"
	// AccountsKey is the key of the file that nats.conf includes.
	AccountsKey = "accounts.conf"
	// SystemSecret is in the NATS namespace and signs in to the system account.
	SystemSecret  = "flyerbase-nats-sys"
	systemAccount = "SYS"
	// SeedSecret is in each env's namespace and signs its services in to NATS.
	// The env chart takes it as nats.nkeySecret.
	SeedSecret = "flyerbase-nats"
	// SeedKey is the seed's key in both Secrets.
	SeedKey = "seed"
	// PublicKey is the public key's key in both.
	PublicKey = "publicKey"
)

// account is one NATS account in the ConfigMap.
type account struct {
	PublicKey string `json:"publicKey"`
	// EventLog is what the env may store; the server counts every replica.
	EventLog int64 `json:"eventLog"`
	// Previous is the public key before this one. The server takes it too until
	// PreviousUntil, in Unix seconds, so that services which run with it aren't cut
	// off before they have the new one.
	Previous      string `json:"previous,omitempty"`
	PreviousUntil int64  `json:"previousUntil,omitempty"`
}

// keyOverlap is for how long an environment's previous key is taken beside a new one.
const keyOverlap = time.Hour

// follow gives acc what is to be kept of the account before it.
func (acc account) follow(old account, now time.Time, overlap time.Duration) account {
	acc.Previous, acc.PreviousUntil = old.Previous, old.PreviousUntil
	if old.PublicKey != "" && old.PublicKey != acc.PublicKey {
		acc.Previous, acc.PreviousUntil = old.PublicKey, now.Add(overlap).Unix()
	}
	if acc.Previous == acc.PublicKey || acc.PreviousUntil <= now.Unix() {
		acc.Previous, acc.PreviousUntil = "", 0
	}
	return acc
}

var errNoCapacity = errors.New("not enough storage left in NATS")

// memoryPerReplica bounds the few in-memory buckets an env may make.
const memoryPerReplica = 64 << 20

// renderAccounts writes the accounts block of nats.conf. The system account
// is always there, so a server with no env yet still refuses anonymous
// connections.
func renderAccounts(sysKey string, accounts map[string]account, replicas int64) string {
	var b strings.Builder
	b.WriteString("# Written by flyerbase-environments. Edits are overwritten.\n")
	fmt.Fprintf(&b, "system_account: %s\naccounts {\n", systemAccount)
	fmt.Fprintf(&b, "  %s { users: [{ nkey: %s }] }\n", systemAccount, sysKey)
	for _, name := range slices.Sorted(maps.Keys(accounts)) {
		a := accounts[name]
		users := fmt.Sprintf("{ nkey: %s }", a.PublicKey)
		if a.Previous != "" {
			users += fmt.Sprintf(", { nkey: %s }", a.Previous)
		}
		fmt.Fprintf(&b, "  %q { jetstream { max_mem: %d, max_file: %d }, users: [%s] }\n",
			name, memoryPerReplica*replicas, a.EventLog*replicas, users)
	}
	b.WriteString("}\n")
	return b.String()
}

// Accounts keeps the NATS accounts.
type Accounts struct {
	Client client.Client
	// Namespace is where NATS runs.
	Namespace string
	// URL of the NATS servers. A headless service's name resolves to every
	// server, and an account is ready once each of them accepts it.
	URL string
	// Replicas of each stream: the server counts them all against a limit.
	Replicas int64
	// Capacity is the file storage of one server. Accounts whose limits add
	// up to more than the servers can hold are refused: a single server
	// would not start with them.
	Capacity int64
	// Servers is how many NATS servers share the streams.
	Servers int64
	// Overlap is for how long an env's previous key works beside a new one. 0
	// means an hour.
	Overlap time.Duration
}

// Init makes the system account and the accounts file, which NATS waits for.
func (a *Accounts) Init(ctx context.Context) error {
	return a.update(ctx, func(map[string]account) error { return nil })
}

// Set adds or changes one env's account. If a previous key still works, it returns how
// long that will be so. Call it again then, to take the key out.
func (a *Accounts) Set(ctx context.Context, name string, acc account) (time.Duration, error) {
	var left time.Duration
	err := a.update(ctx, func(m map[string]account) error {
		now := time.Now()
		acc = acc.follow(m[name], now, cmp.Or(a.Overlap, keyOverlap))
		if left = 0; acc.Previous != "" {
			left = max(time.Second, time.Unix(acc.PreviousUntil, 0).Sub(now))
		}
		if m[name] == acc {
			return nil
		}
		m[name] = acc
		var sum int64
		for _, x := range m {
			sum += x.EventLog
		}
		if total := a.Capacity * a.Servers / a.Replicas; a.Capacity > 0 && sum > total {
			return fmt.Errorf("%w: event logs would add up to %d MiB of %d MiB", errNoCapacity, sum>>20, total>>20)
		}
		return nil
	})
	return left, err
}

// Delete deletes the account's streams, then takes the account out of the
// servers' configuration. An account that isn't there is already deleted.
func (a *Accounts) Delete(ctx context.Context, name string) error {
	var cm corev1.ConfigMap
	if err := a.Client.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: AccountsConfigMap}, &cm); err != nil {
		return client.IgnoreNotFound(err)
	}
	if _, ok := cm.Data[name+".json"]; !ok {
		return nil
	}
	if err := a.purge(ctx, name); err != nil {
		return err
	}
	return a.update(ctx, func(m map[string]account) error { delete(m, name); return nil })
}

func (a *Accounts) update(ctx context.Context, change func(map[string]account) error) error {
	sys, err := ensureKey(ctx, a.Client, client.ObjectKey{Namespace: a.Namespace, Name: SystemSecret}, nil)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: AccountsConfigMap, Namespace: a.Namespace}}
	// A conflicting write by another reconcile fails here and is retried,
	// so no account is lost.
	result, err := controllerutil.CreateOrUpdate(ctx, a.Client, cm, func() error {
		accounts := map[string]account{}
		for k, v := range cm.Data {
			name, ok := strings.CutSuffix(k, ".json")
			if !ok {
				continue
			}
			var acc account
			if err := json.Unmarshal([]byte(v), &acc); err != nil {
				return fmt.Errorf("%s in ConfigMap %s: %w", k, AccountsConfigMap, err)
			}
			accounts[name] = acc
		}
		if err := change(accounts); err != nil {
			return err
		}
		cm.Data = map[string]string{AccountsKey: renderAccounts(sys.public, accounts, a.Replicas)}
		for name, acc := range accounts {
			raw, err := json.Marshal(acc)
			if err != nil {
				return err
			}
			cm.Data[name+".json"] = string(raw)
		}
		setManagedBy(cm)
		return nil
	})
	if err == nil && result != controllerutil.OperationResultNone {
		remount(ctx, a.Client, a.Namespace, "nats", cm.ResourceVersion)
	}
	return err
}

// remount has the pods of an app see a changed ConfigMap now. The kubelet
// looks at its files again when a pod changes, else about once a minute.
func remount(ctx context.Context, c client.Client, ns, app, version string) {
	var pods corev1.PodList
	err := c.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app.kubernetes.io/name": app})
	for i := range pods.Items {
		p := &pods.Items[i]
		before := client.MergeFrom(p.DeepCopy())
		metav1.SetMetaDataAnnotation(&p.ObjectMeta, "flyerbase.dev/remount", version)
		err = errors.Join(err, client.IgnoreNotFound(c.Patch(ctx, p, before)))
	}
	if err != nil {
		// It only takes longer then.
		ctrl.LoggerFrom(ctx).Error(err, "remount", "namespace", ns, "app", app)
	}
}

// Check reports an error until every server accepts the seed.
func (a *Accounts) Check(ctx context.Context, seed string) error {
	return a.each(ctx, seed, func(nc *nats.Conn, server string) error {
		js, err := nc.JetStream(nats.Context(ctx))
		if err != nil {
			return err
		}
		if _, err := js.AccountInfo(); err != nil {
			return fmt.Errorf("%s: %w", server, err)
		}
		return nil
	})
}

// purge deletes every stream of the account, through the system account.
func (a *Accounts) purge(ctx context.Context, name string) error {
	sys, err := ensureKey(ctx, a.Client, client.ObjectKey{Namespace: a.Namespace, Name: SystemSecret}, nil)
	if err != nil {
		return err
	}
	opt, err := natsconn.Seed(sys.seed)
	if err != nil {
		return err
	}
	secure, err := natsconn.TLS("")
	if err != nil {
		return err
	}
	nc, err := nats.Connect(a.URL, opt, secure, nats.Timeout(5*time.Second))
	if err != nil {
		return err
	}
	defer nc.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	m, err := nc.RequestWithContext(ctx, "$JS.API.ACCOUNT.PURGE."+name, nil)
	if err != nil {
		return fmt.Errorf("purge account %s: %w", name, err)
	}
	var resp struct {
		Error *struct {
			Description string `json:"description"`
		} `json:"error"`
		Initiated bool `json:"initiated"`
	}
	if err := json.Unmarshal(m.Data, &resp); err != nil {
		return err
	}
	if resp.Error != nil || !resp.Initiated {
		return fmt.Errorf("purge account %s: %s", name, m.Data)
	}
	return nil
}

// each connects to every server behind URL in turn.
func (a *Accounts) each(ctx context.Context, seed string, do func(*nats.Conn, string) error) error {
	opt, err := natsconn.Seed(seed)
	if err != nil {
		return err
	}
	u, err := url.Parse(a.URL)
	if err != nil {
		return err
	}
	// The servers are dialed by address, and their certificates hold the name.
	secure, err := natsconn.TLS(u.Hostname())
	if err != nil {
		return err
	}
	addrs, err := net.DefaultResolver.LookupHost(ctx, u.Hostname())
	if err != nil {
		return err
	}
	if n := int64(len(addrs)); n < a.Servers {
		return fmt.Errorf("%d of %d NATS servers are up", n, a.Servers)
	}
	for _, addr := range addrs {
		server := "nats://" + net.JoinHostPort(addr, u.Port())
		nc, err := nats.Connect(server, opt, secure, nats.Timeout(3*time.Second), nats.IgnoreDiscoveredServers(), nats.NoReconnect())
		if err != nil {
			return fmt.Errorf("%s: %w", server, err)
		}
		err = do(nc, server)
		nc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

type key struct{ public, seed string }

// ensureKey reads the nkey in a Secret, or makes one.
func ensureKey(ctx context.Context, c client.Client, name client.ObjectKey, own func(client.Object) error) (key, error) {
	var s corev1.Secret
	err := c.Get(ctx, name, &s)
	if err == nil {
		k := key{public: string(s.Data[PublicKey]), seed: string(s.Data[SeedKey])}
		// The public key goes into the servers' configuration, so derive it
		// rather than trust what the Secret says.
		kp, err := nkeys.FromSeed([]byte(k.seed))
		if err != nil {
			return key{}, fmt.Errorf("secret %s has no valid seed", name)
		}
		if k.public, err = kp.PublicKey(); err != nil || !nkeys.IsValidPublicUserKey(k.public) {
			return key{}, fmt.Errorf("secret %s does not hold a user key", name)
		}
		return k, nil
	}
	if !apierrors.IsNotFound(err) {
		return key{}, err
	}
	kp, err := nkeys.CreateUser()
	if err != nil {
		return key{}, err
	}
	pub, err := kp.PublicKey()
	if err != nil {
		return key{}, err
	}
	seed, err := kp.Seed()
	if err != nil {
		return key{}, err
	}
	s = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name},
		Data: map[string][]byte{SeedKey: seed, PublicKey: []byte(pub)}}
	setManagedBy(&s)
	if own != nil {
		if err := own(&s); err != nil {
			return key{}, err
		}
	}
	if err := c.Create(ctx, &s); err != nil {
		return key{}, err
	}
	return key{public: pub, seed: string(seed)}, nil
}

func setManagedBy(o client.Object) {
	l := o.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	l["app.kubernetes.io/managed-by"] = "flyerbase-environments"
	o.SetLabels(l)
}
