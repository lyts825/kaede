// 本文件在 Windows 上使用作业对象（Job Object）托管子进程及其全部后代，以支持整组终止。
// This file manages child processes and their descendants with a Windows Job Object for group termination.

package platform

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// startCommand 用作业对象管理子进程及其后代。
// 返回的两个回调分别用于终止整个作业和释放宿主句柄。
// It attaches the child process and its descendants to a Job Object; the returned callbacks
// terminate the entire job and close the host job handle, respectively.
func startCommand(cmd *exec.Cmd) (terminate func() error, release func(), err error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("create process job: %w", err)
	}
	closeJob := func() { _ = windows.CloseHandle(job) }
	var attrs syscall.SysProcAttr
	if cmd.SysProcAttr != nil {
		attrs = *cmd.SysProcAttr
	}
	// 先挂起初始线程，确保在子进程有机会创建后代之前将其纳入作业。
	// Start suspended so the process is assigned to the job before it can spawn descendants.
	attrs.CreationFlags |= windows.CREATE_SUSPENDED
	cmd.SysProcAttr = &attrs
	if err := cmd.Start(); err != nil {
		closeJob()
		return nil, nil, err
	}
	pid := uint32(cmd.Process.Pid)
	if err := attachAndResume(job, pid); err != nil {
		// 加入作业或恢复线程失败时必须终止并回收挂起进程，避免残留僵尸挂起进程。
		// If job assignment or resume fails, kill and reap the suspended process to avoid leaving it orphaned.
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		closeJob()
		return nil, nil, err
	}
	return func() error { return windows.TerminateJobObject(job, 1) }, closeJob, nil
}

// attachAndResume 按进程号打开仍挂起的进程，成功加入作业后才允许执行。
// 失败由调用方终止并回收该进程。
// It opens the suspended process by PID, assigns it to the job, and only then resumes its initial thread;
// the caller is responsible for killing and reaping the process on error.
func attachAndResume(job windows.Handle, pid uint32) error {
	// AssignProcessToJobObject 仅需 PROCESS_SET_QUOTA 与 PROCESS_TERMINATE 权限，
	// 须在恢复初始线程前完成关联以确保所有后代都落入同一作业。
	// AssignProcessToJobObject requires only PROCESS_SET_QUOTA and PROCESS_TERMINATE, and must run
	// before resuming the initial thread so every descendant inherits the job.
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return fmt.Errorf("open suspended process: %w", err)
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		return fmt.Errorf("assign process to job: %w", err)
	}
	if err := resumeInitialThread(pid); err != nil {
		return fmt.Errorf("resume suspended process: %w", err)
	}
	return nil
}

// resumeInitialThread 从线程快照定位目标进程的初始线程，并以恢复所需的权限重新打开句柄。
// It locates the target process's initial thread via a thread snapshot and opens it with resume rights.
func resumeInitialThread(pid uint32) error {
	// os/exec 已关闭创建时返回的线程句柄。进程仍处于挂起状态，
	// 可在恢复前按所属进程号查找初始线程。
	// os/exec already closed the thread handle returned at creation; while still suspended,
	// we can locate the initial thread by owner PID before resuming it.
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ThreadEntry32
	// Toolhelp 接口要求每次调用 Thread32First/Thread32Next 前都将 Size 设为结构体大小。
	// Toolhelp requires setting entry.Size to the struct size before Thread32First and each Thread32Next.
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID == pid {
			thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if err != nil {
				return err
			}
			defer windows.CloseHandle(thread)
			_, err = windows.ResumeThread(thread)
			return err
		}
		entry.Size = uint32(unsafe.Sizeof(entry))
	}
	return err
}
