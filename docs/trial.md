# Try ubitofu in fifteen minutes

You start a UniFi controller with three pretend devices on your own machine,
write it out as OpenTofu code, change something in the UniFi UI, and see the
change arrive in the code. Nothing touches your network.

You need:

- Docker with Compose, 3 GB of free memory, and port 8443 free. The first start
  downloads the images.
- [OpenTofu](https://opentofu.org/docs/intro/install/) and git.
- ubitofu, [built from a clone](../README.md#install) of this repository.

## 1. Start the controller

In the clone:

```sh
cd trial
docker compose up -d --wait
for _ in $(seq 120); do docker compose logs devices | grep -q 'devices connected' && break; sleep 5; done
docker compose logs devices | grep 'devices connected' || { docker compose logs --tail 40 devices; false; }
```

This takes about two minutes after the download. You now have a gateway, a
switch and an access point. Look at them at <https://localhost:8443>: accept the
certificate and log in as `admin`, password `unifi-containers-seeded`. Close the
offer to move to UniFi OS Server.

## 2. Write it out as code

```sh
ubitofu init --dir network --url https://localhost:8443 --username admin --insecure
cd network
export UNIFI_USERNAME=admin UNIFI_PASSWORD=unifi-containers-seeded
tofu init
ubitofu doctor
ubitofu generate
```

`reconciled_new.tf` now describes the devices, the network, the WAN and the site.
`COVERAGE.md` lists what ubitofu left out. Import it all:

```sh
tofu plan -out=import.tfplan
tofu apply import.tfplan
```

The plan says `7 to import, 0 to add, 3 to change, 0 to destroy`. The three
changes only record `forget_on_destroy = true` in state for the imported
devices; importing changes nothing in UniFi. Commit what you have:

```sh
git init
git add .
git commit -m 'capture the network'
```

## 3. Change something in UniFi

In the UI, open **UniFi Devices**, click the U7 Pro, open its settings (the gear),
change the name to `Hallway` and apply. Or do the same from the shell:

```sh
id=$(echo unifi_device.u7_pro.id | tofu console | tr -d '"')
api=https://localhost:8443/api
curl -sk -c .ubitofu/cookies -H 'Content-Type: application/json' \
  -d "{\"username\":\"$UNIFI_USERNAME\",\"password\":\"$UNIFI_PASSWORD\"}" -o /dev/null "$api/login"
curl -sk -b .ubitofu/cookies -H 'Content-Type: application/json' \
  -X PUT -d '{"name":"Hallway"}' -o /dev/null "$api/s/default/rest/device/$id"
```

A `tofu apply` now would rename it back. Capture it instead:

```sh
ubitofu reconcile
git diff reconciled_new.tf
```

```diff
-  name                      = "U7 Pro"
+  name                      = "Hallway"
```

```sh
tofu plan
git commit -am 'rename the hallway access point'
```

The plan says `No changes`: the code and the controller agree again.

Try more. Add a WiFi network in the UI, or change a setting in both the code and
the UI, and run `ubitofu reconcile`.

## 4. Clean up

```sh
cd ..
docker compose down -v
rm -rf network
```

Next, [adopt your own network](adopting.md).

## Versions

[`trial/.env`](../trial/.env) sets the versions of the controller and the
devices. ubitofu picks the provider version it was tested with, and writes it to
`providers.tf`.
