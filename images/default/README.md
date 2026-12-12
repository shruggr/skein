# The default image

Its rows are root's kernel operations (`/kernel/objects`, `/kernel/head`, `/kernel/route`,
`/kernel/grant`, role `root`) and the claim row (`/kernel/claim`, role `user`). Its config is empty and
it installs no apps.

An instance made from it is born unclaimed: nobody holds root. The first signed `POST /kernel/claim`
makes its sender root and removes the claim row in the same step. Until then nobody can use the kernel
operations, and nothing is served but those rows.

Copy its `etc/routes.json` into an app's own image (APPS.md §14).
