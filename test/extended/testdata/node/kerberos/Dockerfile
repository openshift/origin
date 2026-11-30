FROM registry.access.redhat.com/ubi10/ubi-minimal

# Kerberos client tools (kinit, ktutil) used by the Kerberos authentication
# smoke test. No KDC is set up anywhere: the test generates a throwaway keytab
# locally and points kinit at an unreachable KDC (127.0.0.1:88), so the only
# thing missing for a successful login is a reachable KDC.
# shadow-utils is needed for useradd (not in the ubi10-minimal base).
RUN microdnf -y install krb5-workstation shadow-utils && \
    microdnf clean all

# The e2e pod runs restricted (RunAsNonRoot); OpenShift assigns a
# namespace-scoped UID anyway, this is only a sane default for local runs.
RUN useradd -u 1000 kerberos
USER 1000
WORKDIR /tmp
