# X.509 (S/MIME) commit and tag signatures

gitdepo verifies commits and tags signed with an X.509 certificate (`git -c gpg.format=x509`, with `gpgsm` or
`smimesign`) next to GPG and SSH signatures.

A signature is **Verified (X.509)** when:

- it is a valid detached PKCS#7/CMS signature of the commit or tag, with one signer;
- the signer certificate chains to a CA certificate in the site's trust store (intermediates may come with the
  signature), and every certificate was valid at the commit (or tag) time;
- the certificate names the committer's email address, and that address is an activated email of the committer's
  account;
- no certificate of the chain is revoked, by the CRLs the certificates name (CRL distribution points).

Verified X.509 commits count as signed for the branch protection "Require signed commits", and the commit and tag
pages show the certificate's subject, issuer and serial number.

## Trust store

Site administration → Signing → X.509 lists the trusted CA certificates (roots or intermediates; an intermediate in the
store is trusted as an anchor itself). Adding and removing one is recorded in the audit log
(`admin.x509_trust_anchor.added` / `.deleted`). Organization trust stores are a follow-up; the table already has an
`owner_id` (0 = the site).

## Revocation

CRLs are downloaded over HTTP(S) through the outbound host policy of webhooks (`[webhook] ALLOWED_HOST_LIST`, external
hosts only by default, so private addresses are refused), without a proxy, and cached per instance (see
`[x509_signatures]` in `app.example.ini`). A CRL must be signed by the certificate's issuer and not be past its next
update. When no CRL can be fetched or checked, the signature is not verified unless `CRL_FAIL_OPEN = true`; a
certificate without CRL distribution points has nothing to check. OCSP is not checked yet.

Like GPG and SSH signatures, the commit time comes from the commit itself.
