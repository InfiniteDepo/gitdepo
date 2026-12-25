# X.509 (S/MIME) commit and tag signatures

gitdepo verifies commits and tags signed with an X.509 certificate (`git -c gpg.format=x509`, with `gpgsm` or
`smimesign`) next to GPG and SSH signatures.

A signature is **Verified (X.509)** when:

- it is a valid detached PKCS#7/CMS signature of the commit or tag, with one signer, using SHA-256, SHA-384 or
  SHA-512 (MD5 and SHA-1 are refused);
- a signing time in the signature (`signingTime`) lies within the certificate's validity, and a certificate with a
  key usage extension allows digital signatures (or content commitment); its extended key usage, if any, includes
  email protection or code signing;
- the signer certificate chains to a CA certificate in the site's trust store (intermediates may come with the
  signature), and every certificate was valid at the commit (or tag) time;
- the certificate names the committer's email address, and that address is an activated email of the committer's
  account;
- no certificate of the chain is revoked, by the CRLs the certificates name (CRL distribution points).

Verified X.509 commits count as signed for the branch protection "Require signed commits", and the commit and tag
pages show the certificate's subject, issuer and serial number. For a certificate that doesn't chain to the trust
store, only the serial number is shown: its subject and issuer are whatever the signer wrote.

## Trust store

Site administration → Signing → X.509 lists the trusted CA certificates (roots or intermediates; an intermediate in the
store is trusted as an anchor itself). Adding and removing one is recorded in the audit log
(`admin.x509_trust_anchor.added` / `.deleted`). Organization trust stores are a follow-up; the table already has an
`owner_id` (0 = the site).

## Revocation

CRLs are downloaded over HTTP(S) through the outbound host policy of webhooks (`[webhook] ALLOWED_HOST_LIST`, external
hosts only by default, so private addresses are refused, also after a redirect), without a proxy (see
`[x509_signatures]` in `app.example.ini`). A CRL must be signed by the certificate's issuer, its this-update time must
not be more than 5 minutes in the future, and it must not be past its next update. A CRL is cached per instance until
its next update (at most `CRL_CACHE_TTL`); a failed download, or a CRL that is already out of date, is remembered for a
minute. Concurrent checks share one download, at most 3 distribution points are tried per certificate, and the whole
revocation check of one signature has one time budget (`CRL_TIMEOUT`).

When no CRL can be fetched or checked, the signature is not verified unless `CRL_FAIL_OPEN = true`; a certificate
without CRL distribution points has nothing to check.

Revocation is judged now, with today's CRL, not at the commit time. Because the commit time comes from the commit
itself (as for GPG and SSH signatures) and CAs drop expired certificates from their CRLs, a certificate that has
expired by now is only accepted when its CRL carries the ExpiredCertsOnCRL extension (2.5.29.60) with a date no later
than the certificate's expiry, so the CRL still lists it if it was revoked. Otherwise a commit signed with it shows
"has expired, and its CRL no longer shows whether it was revoked", also with `CRL_FAIL_OPEN`. This applies to
certificates with CRL distribution points; one without them can't be revoked-checked at any time, so its expired
certificate still verifies on a commit backdated into its validity: a leaked key of such a certificate keeps working
after the certificate has expired. Where that matters, issue signing certificates with CRL distribution points. When
the first CRL of an expired certificate doesn't keep expired certificates, the next distribution point is tried. CRLs
signed with MD5 or SHA-1 are refused.

Not checked yet:

- OCSP;
- `ldap://` distribution points (the default of Active Directory Certificate Services): only `http://` and
  `https://` are fetched, so add an HTTP distribution point to such certificates or set `CRL_FAIL_OPEN`;
- delta CRLs and the issuing distribution point scope of a CRL (they are ignored);
- the revocation of a trust anchor itself, also an intermediate added to the trust store: remove it from the store
  instead.
