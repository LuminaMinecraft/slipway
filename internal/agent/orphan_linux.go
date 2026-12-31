package agent

import "syscall"

// dieWithParent has the kernel stop the app if slipway is killed outright. Otherwise it would
// live on unsupervised, and the next slipway would start a second copy beside it.
func dieWithParent(a *syscall.SysProcAttr, sig syscall.Signal) { a.Pdeathsig = sig }
