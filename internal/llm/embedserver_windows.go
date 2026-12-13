//go:build windows

package llm

import (
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// One job object for the whole process: every server sqllm starts is put in
// it, and the job kills its processes when its last handle closes, which
// happens when sqllm exits, normally or not. (On Windows a child process
// otherwise outlives its parent.)
var (
	jobOnce sync.Once
	job     windows.Handle
	jobErr  error
)

func killWithParent(p *os.Process) error {
	jobOnce.Do(func() {
		h, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			jobErr = err
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			windows.CloseHandle(h)
			jobErr = err
			return
		}
		job = h // never closed: the OS closes it when sqllm exits
	})
	if jobErr != nil {
		return jobErr
	}
	ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.Pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ph)
	return windows.AssignProcessToJobObject(job, ph)
}
