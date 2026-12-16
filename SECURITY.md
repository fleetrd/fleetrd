# Security policy

fleetrd plans and runs changes to production infrastructure, and it handles cloud credentials and secret values. We take reports of security problems seriously and want to fix them before they're public.

## Reporting a vulnerability

Report it privately in either of two ways:

- On GitHub, open the repository's **Security** tab and choose **Report a vulnerability**. Only you and the maintainers can see the report.
- Email **security@fleetrd.com**.

Please don't open a public issue, discussion or pull request for a security problem.

Include as much of this as you can:

- what the problem is and what an attacker could do with it;
- the component affected, such as the CLI, the manager, the provider SDK or a provider, and the commit or version;
- steps to reproduce, or a proof of concept;
- whether anyone else knows about it, and any disclosure date you have in mind.

Don't send real credentials or secrets. If a proof of concept needs a cloud account, use a test account you control.

We'll confirm that we received your report, work with you on a fix, and agree with you on when to disclose. We're happy to credit you in the advisory if you'd like.

## Supported versions

fleetrd is pre-alpha and has no releases yet. Security fixes go to the `main` branch. Once releases begin, this section will list which ones receive fixes.

## Areas of particular concern

Reports about any part of fleetrd are welcome. These areas matter most, because a flaw in them could let a change run without the approval it needs, or expose a secret:

- approvals: forging, replaying or bypassing an approval, or running a plan other than the one approved;
- credentials: anything that lets the manager, a renderer or an unauthorized user reach cloud credentials;
- sensitive values: a secret appearing in a plan, diff, PR comment, log or audit record;
- the audit trail: changing or removing records without detection;
- provider plugins: a provider or manifest that can make fleetrd run code or reach systems it shouldn't.
