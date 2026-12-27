#!/bin/bash
set -e

PODMAN_AUTH_FILE="/home/runner/.config/containers/auth.json"

# Sleep for a 1-5 seconds to avoid ddosing the registry with auth requests
sleep $((1 + RANDOM % 5))
# Initialize the auth file if it doesn't exist or is empty
mkdir -p $(dirname $PODMAN_AUTH_FILE)
if [ ! -s "$PODMAN_AUTH_FILE" ]; then
    echo '{"auths":{}}' > $PODMAN_AUTH_FILE
fi

# Loop through all mounted secret directories
for secret_dir in /home/runner/.docker-secret-*; do
    if [ -d "$secret_dir" ]; then
        config_file="$secret_dir/.dockerconfigjson"
        if [ -f "$config_file" ]; then
            # A secret can hold username and password without the auth field.
            entries=$(jq -c '(.auths // {}) | with_entries(if (.value.auth // "") == "" and .value.username != null then .value.auth = ("\(.value.username):\(.value.password)" | @base64) else . end)' "$config_file")
            # Merge the auth data into the podman auth file
            jq --argjson new "$entries" '{auths: (.auths * $new)}' $PODMAN_AUTH_FILE > ${PODMAN_AUTH_FILE}.tmp
            mv ${PODMAN_AUTH_FILE}.tmp $PODMAN_AUTH_FILE
            # Extract registry, username, and password from the config file
            jq -r 'to_entries[] | select(.value.auth != null) | "\(.key) \(.value.auth)"' <<< "$entries" | while read -r registry auth; do
                username=$(echo "$auth" | base64 -d | cut -d: -f1)
                password=$(echo "$auth" | base64 -d | cut -d: -f2-)
                # A secret that this image does not need must not stop the backup; the pull fails if it was needed.
                if podman login --username "$username" --password "$password" "$registry"; then
                    echo "podman: Successfully logged into $registry"
                else
                    echo "podman: Could not log into $registry" >&2
                fi
            done
        fi
    fi
done

# Run the original command
exec "$@"