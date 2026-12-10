# Upgrading Bragibooks

These steps update the current Go app in Docker. They use the container name and paths from the [Docker install](../README.md#docker). Adjust them for your setup. If you use the Python app, follow [Migrating from the Python app](migration-from-python.md) instead.

## Update the Docker image

1. Read the [GitHub release notes](https://github.com/djdembeck/bragibooks/releases) and choose a versioned image tag. The `develop` tag moves as development builds are published. A versioned release tag keeps your deployment on that release.
2. Check the running version and record the current image before pulling an update:

   ```sh
   curl http://localhost:8888/api/health
   docker inspect --format '{{.Config.Image}} {{.Image}}' bragibooks
   ```

   The health response includes the app version. Keep the image tag and image ID from `docker inspect` for rollback. In particular, a previously pulled `develop` tag can point to a different image after an update. Keep the old image locally if you might need its ID.
3. Let active jobs finish, then stop the container:

   ```sh
   docker stop bragibooks
   ```

   The README's container uses `--rm`, so Docker removes it when it stops. If your container was created without `--rm`, remove the stopped container before reusing its name.
4. Back up the entire host directory mounted at `/config`, including `bragibooks.db` and any `bragibooks.db-wal` and `bragibooks.db-shm` files. Also back up your input, output, and completed audio directories. If `DATABASE_PATH` points outside `/config`, back up that database and its sidecars too. Choose new backup destinations outside the directories you are copying. For the README's config path, for example:

   ```sh
   sudo cp -a "$PWD/config" "$PWD/config-before-upgrade"
   ```

   The default container writes `/config` as UID 99, and saved YAML files use mode 0600. Run the copy with an account that can read the whole mount, for example with `sudo`. Check that the copy completed before you continue. Bragibooks does not make this backup for you. Keep the backup until you no longer need to roll back.
5. Pull the new image. Replace `vX.Y.Z` with the release tag you chose:

   ```sh
   docker pull ghcr.io/djdembeck/bragibooks:vX.Y.Z
   ```

   If you use Docker Hub, use the corresponding `djdembeck/bragibooks` image instead. If you track `develop`, pull that tag instead of `vX.Y.Z`.
6. Start a new container using your original Docker command, the same mounts and settings, and the new image tag. The [Docker install command](../README.md#docker) is an example. Keep `/config` mounted so the new container uses your existing database. Bragibooks applies pending database schema migrations automatically at startup.
7. Open the app and check your books and settings. Run `curl http://localhost:8888/api/health` again and check the reported version. If startup fails, inspect the container log with `docker logs bragibooks` while the container is running, or use your deployment's logs.

### Recover startup logs

For the README command, `--rm` removes the container when it exits. If it exits before you can read its logs, start it without `--rm` so you can inspect the stopped container's logs.

## Roll back

Database migrations run at startup, so do not assume an older image can use a database changed by the newer one. Restoring the pre-upgrade backup also restores the earlier books and settings state. Work recorded since the backup will no longer appear in that database. Audio files changed since the upgrade are not undone by restoring the database.

1. Stop the new container and remove it if it was not created with `--rm`.
2. Move the current `/config` directory aside, for example `mv "$PWD/config" "$PWD/config-after-upgrade"`. Restore the pre-upgrade backup to the original mount path. If you used a separate `DATABASE_PATH`, move that database and its `-wal` and `-shm` sidecars aside, then restore the backed-up database and sidecars to their original paths before startup. Do not copy the backup over the current files, because leftover sidecars can replay changes from the newer database. Restore audio from its backup separately if needed.
3. Keep remote access blocked before you start the restored container. Disable the reverse proxy route, or publish the Docker port on loopback only with `--publish 127.0.0.1:8888:8000` instead of `--publish 8888:8000`.
4. Start the container with the same mounts and settings, using the previous versioned image tag. If you were tracking `develop`, use the image ID you recorded before the update, provided that image is still available locally. Do not use the current `develop` tag as a substitute for the old image.
5. Check `/api/health`, the Books screen, and your settings again. Then check the External API state. The restored database may re-enable an old key or API state that you changed after the backup. Disable the API if you do not need it, and rotate any key you revoked or replaced.
6. Restore normal remote access only after those checks finish.

For Python-to-Go rollback, use the separate steps in [Migrating from the Python app](migration-from-python.md#rolling-back-to-the-python-app).
