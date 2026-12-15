.PHONY: test
test:
	make -C ../../tests test GINKGO_EXTRA_ARGS=--focus="pki.openshift.io/v1"

.PHONY: update
update:
	make -C ../.. update API_GROUP_VERSIONS="pki.openshift.io/v1"
