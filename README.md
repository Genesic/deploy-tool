# deploy-tool

A Go package for deploying Go services from your own machine to a server over SSH: it tests and builds one pushed commit, uploads the binaries and config files, restarts the systemd services and checks them. The server needs no git access and no Go toolchain.

Work in progress: there is no usable version yet.
