package events

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Error sources. Text is only kept for the ones in textSources.
const (
	SrcNetwork  = "network"
	SrcDisk     = "disk"
	SrcOBS      = "obs"
	SrcDatabase = "database"
	SrcProgram  = "program"
)

var (
	errSources  = []string{SrcNetwork, SrcDisk, SrcOBS, SrcDatabase, SrcProgram}
	textSources = []string{SrcNetwork, SrcDisk, SrcOBS, SrcDatabase}

	errCodes = []string{
		"other", "timeout", "canceled", "refused", "reset", "dns", "unreachable", "tls", "closed", "eof",
		"not_found", "exists", "permission", "disk_full", "in_use", "read_only", "invalid",
		"unavailable", "too_many", "too_big", "conflict", "auth", "internal", "exit_status",
	}
)

func textApproved(src any) bool {
	s, _ := src.(string)
	return slices.Contains(textSources, s)
}

// Windows errors that Go does not map to a portable one.
var windowsErrnos = map[syscall.Errno]string{
	32:    "in_use",    // ERROR_SHARING_VIOLATION
	33:    "in_use",    // ERROR_LOCK_VIOLATION
	39:    "disk_full", // ERROR_HANDLE_DISK_FULL
	112:   "disk_full", // ERROR_DISK_FULL
	10053: "reset",     // WSAECONNABORTED
	10054: "reset",     // WSAECONNRESET
	10060: "timeout",   // WSAETIMEDOUT
	10061: "refused",   // WSAECONNREFUSED
	10065: "unreachable",
}

func errnoCode(errno syscall.Errno) string {
	if code, ok := windowsErrnos[errno]; ok && isWindows {
		return code
	}
	switch errno {
	case syscall.ENOSPC:
		return "disk_full"
	case syscall.EROFS:
		return "read_only"
	case syscall.EBUSY:
		return "in_use"
	case syscall.ECONNREFUSED:
		return "refused"
	case syscall.ECONNRESET, syscall.EPIPE, syscall.ECONNABORTED:
		return "reset"
	case syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.ENETDOWN:
		return "unreachable"
	case syscall.ETIMEDOUT:
		return "timeout"
	}
	switch {
	case errors.Is(errno, fs.ErrNotExist):
		return "not_found"
	case errors.Is(errno, fs.ErrPermission):
		return "permission"
	case errors.Is(errno, fs.ErrExist):
		return "exists"
	}
	return "other"
}

var grpcCodes = map[codes.Code]string{
	codes.Canceled: "canceled", codes.DeadlineExceeded: "timeout", codes.NotFound: "not_found",
	codes.AlreadyExists: "exists", codes.PermissionDenied: "permission", codes.ResourceExhausted: "too_many",
	codes.Unavailable: "unavailable", codes.Unauthenticated: "auth", codes.Aborted: "conflict",
	codes.InvalidArgument: "invalid", codes.FailedPrecondition: "conflict", codes.Internal: "internal",
}

// describeError says what kind of error err is and where it came from. The text is empty unless the
// source is approved, and has been through CleanText.
func describeError(err error) (code, src, text string) {
	code, src = "other", SrcProgram
	if err == nil {
		return code, src, ""
	}
	defer func() {
		if recover() != nil {
			code, src, text = "other", SrcProgram, ""
		}
	}()
	inner := errorText(err)

	var (
		grpcErr  interface{ GRPCStatus() *status.Status }
		dnsErr   *net.DNSError
		opErr    *net.OpError
		urlErr   *url.Error
		pathErr  *fs.PathError
		linkErr  *os.LinkError
		sysErr   *os.SyscallError
		errno    syscall.Errno
		exitErr  *exec.ExitError
		hasErrno = errors.As(err, &errno)
	)
	switch {
	case errors.As(err, &grpcErr):
		st := grpcErr.GRPCStatus()
		code, src, inner = "other", SrcDatabase, st.Message()
		if c, ok := grpcCodes[st.Code()]; ok {
			code = c
		}
	case errors.As(err, &dnsErr):
		// The error names the host that was looked up, so only its cause is kept.
		code, src, inner = "dns", SrcNetwork, dnsErr.Err
	case errors.As(err, &opErr):
		src, inner = SrcNetwork, opErr.Op+" "+opErr.Err.Error()
	case errors.As(err, &urlErr):
		src, inner = SrcNetwork, urlErr.Err.Error()
	case errors.As(err, &pathErr):
		src, inner = SrcDisk, pathErr.Op+" "+pathErr.Err.Error()
	case errors.As(err, &linkErr):
		src, inner = SrcDisk, linkErr.Op+" "+linkErr.Err.Error()
	case errors.As(err, &sysErr):
		src, inner = SrcDisk, sysErr.Syscall+" "+sysErr.Err.Error()
	case errors.As(err, &exitErr):
		// What a program such as FFmpeg printed can hold file names.
		code, inner = "exit_status", ""
	case strings.HasPrefix(inner, "SQL") || strings.Contains(inner, "SQLITE_"):
		src = SrcDatabase
	}
	if code == "other" && hasErrno {
		code = errnoCode(errno)
	}
	if code == "other" {
		var timeout interface{ Timeout() bool }
		switch {
		case errors.Is(err, context.Canceled):
			code = "canceled"
		case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
			code = "timeout"
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			code = "eof"
		case errors.Is(err, net.ErrClosed), errors.Is(err, fs.ErrClosed):
			code = "closed"
		case errors.Is(err, fs.ErrNotExist):
			code = "not_found"
		case errors.Is(err, fs.ErrPermission):
			code = "permission"
		case strings.Contains(inner, "tls: ") || strings.Contains(inner, "x509: "):
			code = "tls"
		}
	}
	if !textApproved(src) {
		return code, src, ""
	}
	return code, src, CleanText(inner)
}

// errorText is err.Error(), or "" for an error that cannot describe itself, such as a nil *fs.PathError.
// Logging one must do no harm.
func errorText(err error) (text string) {
	defer func() { _ = recover() }()
	return err.Error()
}

// AddError describes err in the err_code, err_src and err_text fields of f.
func (f F) AddError(err error) F {
	if err == nil {
		return f
	}
	f["err_code"], f["err_src"], f["err_text"] = describeError(err)
	return f
}

// AddOBSError is AddError for an error that OBS or its connection returned.
func (f F) AddOBSError(err error) F {
	if f.AddError(err); err != nil && f["err_src"] == SrcProgram {
		f["err_src"], f["err_text"] = SrcOBS, CleanText(errorText(err))
	}
	return f
}

const maxErrText = 200

var wordRe = regexp.MustCompile(`^([("\[{<]*)([A-Za-z][A-Za-z'-]*|[0-9]+)([)"\]}>.,:;!?]*)$`)

// CleanText keeps only words that are known to appear in network, disk, OBS and database errors, and
// short numbers such as status codes. Everything else, which could be a name, a path or an address,
// becomes "…". Nothing gets through by being unexpected.
func CleanText(s string) string {
	if len(s) > 4096 {
		s = s[:4096]
	}
	var out []string
	prev := ""
	for _, word := range strings.Fields(s) {
		m := wordRe.FindStringSubmatch(word)
		keep := ""
		if m != nil {
			core := strings.ToLower(m[2])
			_, known := errWords[core]
			switch {
			case known:
				keep, prev = core, core
			case core[0] >= '0' && core[0] <= '9' &&
				(len(core) <= 3 || (len(core) == 4 && (prev == "code" || prev == "status" || prev == "close" || prev == "error"))):
				keep, prev = core, ""
			}
			if keep != "" && strings.HasSuffix(m[3], ":") {
				keep += ":"
			}
		}
		if keep == "" {
			prev = ""
			if len(out) > 0 && out[len(out)-1] == "…" {
				continue
			}
			keep = "…"
		}
		out = append(out, keep)
	}
	if !slices.ContainsFunc(out, func(w string) bool { return w != "…" }) {
		return ""
	}
	text := strings.Join(out, " ")
	for len(text) > maxErrText {
		cut := strings.LastIndexByte(text, ' ')
		if cut < 0 {
			return ""
		}
		text = text[:cut]
	}
	return text
}

func errText(v any) (any, bool) {
	s, ok := v.(string)
	if !ok {
		return nil, false
	}
	s = CleanText(s)
	return s, s != ""
}

// errWords are the only words an error's text can contain. Do not add anything that could be a name.
var errWords = wordSet(`
a about abnormal abort aborted accept access active actively address after again algorithm all allocate
allowed already an and another any are argument as at attempt attempts authentication automatic available
awaiting bad base be because been before being below bind bit body broken buffer bus busy but by bytes
call called can canceled cancelled cannot capture certificate change changed changing check chunk cleanly
client close closed closing code collection command commit complete completed config configuration
configured conflict connect connected connecting connection connections constraint contention context
control corrupt could create created creating current currently data database deadline decode default
delete denied descriptor detected device did dial directory disabled disallowed disconnected disk
does document down drive due during each empty enabled encode encoder end ended entity eof error errors exceeded
exec executable exist existing exists expected expired exit exited failed failure family fatal field file
files flush for forcibly format found frame from full function generate get getsockopt goaway gone got
had handle handshake has have header hello host http i identified identify if illegal in inactive index
init input installed insufficient interface internal interrupted into invalid io is it its large
launch length limit line link list listen local lock locked long lookup lost lstat malformed malloc
marshal match maximum may memory message method misbehaving missing mkdir mode modified module more
name network no non nil not number object obs of off offset old on one only op open opened operation or
other out output outstanding overflow parameter parse password pause paused peer pending permission
permitted pipe please poll pool port precondition process profile prohibited properly protocol quota
range rate reachable reached read reading ready reason received record recording refused rejected
remote remove rename replay reply request requested requests required reset resolve resource response
resume retry returned route row rows running same scene schema second seconds security seek send
sendrequest server service session set shutdown signal size socket software some source space specified
sql start started starting stat state status still stop stopped storage stream streaming string studio
such support supported switching sync syntax syscall system tcp temp temporarily temporary than that the
their there thread time timed timeout tls to token too tried trust truncate truncated try trying type
udp unable unauthenticated unauthorized unavailable unexpected unique unknown unlink unmarshal
unreachable unrecognized unsupported until update upgrade use used user valid value verify version
volume wait waiting was websocket were when which while with within without write writing wrong wsaconnect
wsarecv wsasend x509
getrecordstatus startrecord stoprecord resumerecord getprofilelist getprofileparameter setprofileparameter
splitrecordfile getinputlist getsourcescreenshot getrecorddirectory setrecorddirectory getstreamstatus
recordfilechanged createfile writefile readfile movefileex fsync chmod chdir readdirent
`)

func wordSet(s string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, w := range strings.Fields(s) {
		set[w] = struct{}{}
	}
	return set
}
