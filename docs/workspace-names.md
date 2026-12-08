# Workspace names

Each workspace the console orders gets its own name, such as
`acme.example.com`. Its sites live below it, such as `blog.acme.example.com`.
The console never orders a server that would only have an address made from
its IP, so until workspace names are set up, ordering is unavailable and the
order pages say so.

This guide is for the owner of a console, or anyone who hosts their own.
Every name here is an example. Use your own domain.

## 1. Make the domain in DigitalOcean

1. Pick a domain you own that is used for nothing else. A separate domain
   keeps customer sites away from your own cookies and mail. The console
   refuses to start when its own address is this domain or a name under it.
2. Point the domain's name servers at DigitalOcean at your registrar.
3. In DigitalOcean, open Networking, then Domains, and add `example.com`.

The console adds and removes only the records it creates for workspaces.

## 2. Make the token

Create a DigitalOcean API token with a custom scope. It needs these four
domain scopes and nothing else:

- `domain:read`
- `domain:create`
- `domain:update`
- `domain:delete`

Save the token in a file that only the console can read. Keep it outside the
repository, for example `~/.hatch/do-workspace-domains-token`. Never put it in
an environment variable, a commit or a chat.

## 3. Set the two settings

```sh
HATCHYARD_WORKSPACE_DOMAIN=example.com
HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE=/path/to/token-file
```

Set both or neither: with only one of them set, the console refuses to start
and says so.

Restart the console. Open Admin, then Health. The card "Workspace names"
should say "On". If the token is wrong or cannot see the domain, Health says
so and names stay off. If DigitalOcean could not be reached just then, the
console checks again every few minutes and turns names on by itself once the
check passes.

While names are set up but off, the console takes no new orders: every
workspace gets its name, and the name can't be made just then. The order form
says so. Everything else keeps working.

Do not change `HATCHYARD_WORKSPACE_DOMAIN` while workspaces have names under
the old domain. The console removes each record only under the domain it was
made in, so it keeps those workspaces' servers and says why. Set the domain
back, or remove the records by hand.

## 4. What customers see

- The order form has a field "Workspace address". It shows the full name the
  workspace will have, for example `acme.example.com`.
- A name is 3 to 32 letters, digits or hyphens. It starts with a letter and
  does not end with a hyphen. Some names are kept back, such as `www`, `api`
  and `admin`.
- Names are unique. A deleted name is held for 30 days before anyone else can
  take it. A name whose order failed before its records were made is free
  again as soon as that order is deleted.
- On first boot the workspace waits on a "naming" step while the console
  creates two records: `acme.example.com` and `*.acme.example.com`. Both
  point to the workspace's server. No IP address is shown to the customer.
- Deleting a workspace removes its records first. The console never frees a
  server while its records remain.

## 5. Suspend and restore

A site admin can suspend a workspace, for example after an abuse report.

1. Open Admin, then All servers.
2. Choose the workspace, give a reason, and suspend it.

Its name stops answering, because the console removes its records. The
customer still signs in and sees "This workspace is suspended. Contact
support at `abuse@example.com`." (when the abuse address below is set).
Restore it from the same page, with a reason, and the records come back.
Both actions are recorded in the audit log.

## 6. Apply to the Public Suffix List

Browsers treat a name such as `acme.example.com` as part of `example.com`
unless the domain is on the Public Suffix List (PSL). Listing it gives each
workspace:

- its own site boundary, so one customer's cookies and storage are separate
  from another's;
- its own certificate rate limit, so one busy workspace does not use up the
  limit for everyone.

It is free but slow. Expect weeks. Things to know:

- The PSL asks that the domain has more than 2 years of registration left.
  Renew for several years first.
- The PSL rejects entries whose only purpose is to avoid Let's Encrypt rate
  limits. Do not argue for that. The honest reason is customer isolation, and
  that is the reason to give.
- If you need higher Let's Encrypt limits and the PSL is not the right tool,
  Let's Encrypt has its own rate-limit adjustment request form. Use that.

Open a pull request on the PSL's GitHub repository. The entry goes in the
private section, with a `_psl` TXT record on the domain to prove you own it,
as their instructions describe.

## 7. Add the domain to Google Search Console

Add `example.com` as a domain property and verify it with the TXT record
Search Console gives you. Then you see reports of phishing or harmful pages
that Google finds on customer sites, and can act on them quickly.

## 8. Create the abuse mailbox

1. Create a mailbox such as `abuse@example.com` that a person reads.
2. Set it on the console:

   ```sh
   HATCHYARD_ABUSE_EMAIL=abuse@example.com
   ```

3. The console then publishes it at `/.well-known/security.txt` on the console
   address, and names it in the suspended banner. If the address is not a plain
   email address, the console refuses to start and says so. Without the
   setting, `security.txt` answers 404 and the banner says only "Contact
   support."

The file's expiry date is one year ahead and moves with the clock, so it never
goes stale.

## 9. The acceptable-use clause

Customers run their own sites on names you give them. Your terms should say
what is not allowed (for example phishing, malware, spam and anything
illegal), and that you may suspend a workspace to stop abuse. The owner and a
lawyer write this clause. It is not part of the software.

## 10. Workspaces that already have an IP-based address

Workspaces ordered before names were required keep their current address. A
server from such an order that is still setting up can still finish and
register at that address; no new order gets one.
Moving one to a name later is a separate step, "adopt a name". It is not part
of this change.
