# csi-rclone Helm repository

This branch holds nothing but the Helm chart index, which the release workflow
updates on every stable release; the source lives on `main`.

```sh
helm repo add csi-rclone https://ruakij.github.io/csi-rclone
helm repo update
helm install csi-rclone csi-rclone/csi-rclone -n kube-system
```
