# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 James Braid
"""Single source of truth for controller test-target pins.

Contract: one version pin per flavor lineage; every image reference and
version expectation derives from these constants (env-overridable at the
fixture layer, never here).

Image references carry a digest as well as a tag, because the tag alone does
not identify a build. unifi-containers rebuilds a published version in place
when the image changes without an upstream change — 10.4.57-sim has been
rebuilt three times — and states outright that build numbers are a git
concept that never appears as an image tag. The rebuilds that matter here
taught the images to prove their own readiness, and nothing observable from
outside distinguishes them: the healthcheck's command string is identical
across builds, only the implementation inside changed. testcontainers will
not re-pull a tag it already holds, so a warm cache would silently run the
build whose readiness this suite no longer waits for. The digest is what
makes that impossible; the tag is kept for readability.

Never use the sliding tags (`latest` / `sim` / `seeded`, and the UniFi OS
lanes' `network10*` / `network11*`). They follow the highest upstream
release, so the next one would become a controller-version jump hiding behind
a tag that looks like a variant selector.

unifi-containers publishes under ghcr.io/oddparts. A UniFi OS tag names the
Network version first and the UniFi OS version second:
`10.6.109-uos6.0.24-sim` is Network 10.6.109 on UniFi OS 6.0.24.
"""

NETWORK_REPO = "ghcr.io/oddparts/unifi-network"
UOS_REPO = "ghcr.io/oddparts/unifi-os-server"

NETWORK_VERSION = "10.6.109"
# UniFi OS Server from unifi-containers' network10 lane, and the Network app
# that installer bundles. The image tag carries both.
UOS_VERSION = "6.0.24"
UOS_NETWORK_VERSION = "10.6.109"
# The build behind each version pin, for the error message when a stale local
# image is what actually booted.
NETWORK_BUILD = "10.6.109-5"  # git tag network/10.6.109-5
UOS_BUILD = "6.0.24-2"  # git tag uos-network10/6.0.24-2
# unifi-emu, which releases the herder binary and the synthetic device image
# from one tag. The binary carries its matching image reference compiled in,
# so pinning the version pins both halves and neither can float. No digest:
# a unifi-emu release tag is immutable, never rebuilt in place.
EMU_VERSION = "0.7.0"

# unifi-network:10.6.109-seeded
SEEDED_DIGEST = "sha256:064952461b435a4fca25f7fb3435d67bc9ed2f5efbce983fae4dfbc41c5b7c74"
# unifi-network:10.6.109-sim
SIM_DIGEST = "sha256:a02e0a01da9868895efdeff6398f31e9110f91eaeacf3dd6a3f14a93c724e002"
# unifi-os-server:10.6.109-uos6.0.24-sim
UOS_DIGEST = "sha256:aea618f67fdf27aa16be13d7b1c2b420d40ad54ead7c8e8336101aed7004cf55"
# unifi-os-server:10.6.109-uos6.0.24-seeded
UOS_SEEDED_DIGEST = "sha256:3a6855d916ad342193e324ea31990a2e2fb9ba8a5f2fbf92085170da755f5152"

SEEDED_IMAGE = f"{NETWORK_REPO}:{NETWORK_VERSION}-seeded@{SEEDED_DIGEST}"
SIM_IMAGE = f"{NETWORK_REPO}:{NETWORK_VERSION}-sim@{SIM_DIGEST}"
UOS_IMAGE = f"{UOS_REPO}:{UOS_NETWORK_VERSION}-uos{UOS_VERSION}-sim@{UOS_DIGEST}"
EMU_SYNTHETIC_IMAGE = f"ghcr.io/oddparts/unifi-emu:{EMU_VERSION}"
# The owner-seeded UOS variant: headless 443 login (unifi-core /api/setup),
# real empty site, no 7443 direct port. Its own flavor, distinct from the
# -sim UOS above — the native-dialect (443) test target.
UOS_SEEDED_IMAGE = (
    f"{UOS_REPO}:{UOS_NETWORK_VERSION}-uos{UOS_VERSION}-seeded@{UOS_SEEDED_DIGEST}"
)

# The Network 11 line: unifi-containers' network11 lane, UniFi OS 6 with a
# Network 11 chosen by hand. Its own version pin, because the lane moves
# independently of the network10 lane above.
UOS6_VERSION = "6.0.24"
UOS6_BUILD = "6.0.24-2"  # git tag uos-network11/6.0.24-2
# The Network app each image runs. -seeded boots straight onto Network 11;
# -upgrade boots onto the 10.6 release with 11 staged beside it, because
# Network 11 re-keys object ids only when it migrates an existing 10.x
# database, which a fresh install never shows.
UOS6_NETWORK_VERSION = "11.1.61"
UOS6_UPGRADE_FROM_VERSION = "10.6.109"

# unifi-os-server:11.1.61-uos6.0.24-seeded
UOS6_SEEDED_DIGEST = "sha256:56199c44b76d9f2139602271b013cfd17fdb5cc1b7698e3632a53dc942f0fa50"
# unifi-os-server:11.1.61-uos6.0.24-upgrade
UOS6_UPGRADE_DIGEST = "sha256:8daca7ad434b30487857389b4667c1a93b5cc5f0a74fc326c3cbeb86c1f5d3df"

UOS6_SEEDED_IMAGE = (
    f"{UOS_REPO}:{UOS6_NETWORK_VERSION}-uos{UOS6_VERSION}-seeded@{UOS6_SEEDED_DIGEST}"
)
UOS6_UPGRADE_IMAGE = (
    f"{UOS_REPO}:{UOS6_NETWORK_VERSION}-uos{UOS6_VERSION}-upgrade@{UOS6_UPGRADE_DIGEST}"
)

#: Port the images serve their readiness verdict on: GET /readyz, 200 once
#: ready and 503 until then. Same probe the healthcheck runs, reachable by a
#: caller that did not start the container and so cannot read docker's verdict.
READYZ_PORT = 9099
READYZ_PATH = "/readyz"

# The provider under test, pinned for the same reason the images are. An
# unpinned `source` resolves to whatever the registry serves that day, so a
# scenario's result would depend on the date it ran, and the parked write
# scenarios would keep citing a version nothing held them to.
#
# The source is fully qualified because the fork is published only to
# registry.terraform.io; the OpenTofu registry has no oddparts namespace.
# Both darwin_arm64 and linux_amd64 are published, so local Colima runs and
# the CI step both resolve. The fork published as jamesbraid/unifi up to
# 0.118.0; every release here, the upgrade-from one included, is also
# under oddparts/unifi, the only address that gets new releases.
PROVIDER_SOURCE = "registry.terraform.io/oddparts/unifi"
# 0.116.0 is the first release that supports Network 11: it imports a UUID
# handle, re-homes a re-keyed object, and refuses a stale id with an error.
# 0.116.1 also accepts a value the controller fills on update. 0.117.0 adds
# the WireGuard peer's preshared_key and the VPN client fields, so generate
# and reconcile now see those attributes. 0.118.0 builds on the SDK for
# Network 10.6.109 and 11.1.61, the releases the console images run, and
# makes unifi_setting's global_network.default_security_posture read-only.
# 0.118.2 and 0.118.3 fix unifi_device writes of port_override blocks and
# radio_table entries that failed the apply. A tag is not enough to move
# this pin; `tofu init` installs only what the registry lists.
PROVIDER_VERSION = "0.118.3"
# The release sites ran before Network 11. The scenario that rekeys state an
# older release wrote adopts with this one, then moves to PROVIDER_VERSION.
PROVIDER_UPGRADE_FROM_VERSION = "0.114.0"
