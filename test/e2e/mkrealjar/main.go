// mkrealjar 生成可在真实 HotSpot JVM 上直接 `java -jar` 运行的可执行 JAR（含未压缩 BOOT-INF/lib/dep.jar 供 zipx 增量拆分复用）。
// 用法：go run ./test/e2e/mkrealjar <out.jar> <version> [port]
package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const javaSrc = `import com.sun.net.httpserver.HttpServer;
import java.io.ByteArrayOutputStream;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.zip.ZipEntry;
import java.util.zip.ZipInputStream;

public class Main {
    private static String readResource(String path) throws Exception {
        try (InputStream in = Main.class.getResourceAsStream(path)) {
            if (in == null) return "missing";
            ByteArrayOutputStream bos = new ByteArrayOutputStream();
            byte[] buf = new byte[1024];
            int n;
            while ((n = in.read(buf)) > 0) bos.write(buf, 0, n);
            return bos.toString(StandardCharsets.UTF_8).trim();
        }
    }

    private static String readNestedDep() throws Exception {
        try (InputStream raw = Main.class.getResourceAsStream("/BOOT-INF/lib/dep.jar")) {
            if (raw == null) return "no-dep-jar";
            try (ZipInputStream zis = new ZipInputStream(raw)) {
                ZipEntry e;
                while ((e = zis.getNextEntry()) != null) {
                    if ("dep.txt".equals(e.getName())) {
                        ByteArrayOutputStream bos = new ByteArrayOutputStream();
                        byte[] buf = new byte[512];
                        int n;
                        while ((n = zis.read(buf)) > 0) bos.write(buf, 0, n);
                        return bos.toString(StandardCharsets.UTF_8).trim();
                    }
                }
            }
        }
        return "no-dep-txt";
    }

    public static void main(String[] args) throws Exception {
        String portStr = System.getenv("PORT");
        int port = (portStr != null && !portStr.isEmpty()) ? Integer.parseInt(portStr) : 18513;
        String ver = readResource("/ver.txt");
        String dep = readNestedDep();
        String body = "FERRY_REAL_JVM " + System.getProperty("java.version")
            + " " + System.getProperty("java.vm.name")
            + " " + ver + " " + dep + "\n";
        byte[] payload = body.getBytes(StandardCharsets.UTF_8);
        HttpServer srv = HttpServer.create(new InetSocketAddress("127.0.0.1", port), 0);
        srv.createContext("/health", ex -> {
            ex.sendResponseHeaders(200, payload.length);
            try (OutputStream os = ex.getResponseBody()) {
                os.write(payload);
            }
        });
        srv.start();
    }
}
`

func buildInnerDepJar() ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("dep.txt")
	if err != nil {
		return nil, err
	}
	if _, err := w.Write([]byte("dep-shared-ok\n")); err != nil {
		return nil, err
	}
	// 填充确定性字节，使 BOOT-INF/lib/dep.jar 远大于主类字节，触发 zipx 增量拆分（< 80% 阈值）。
	pw, err := zw.CreateHeader(&zip.FileHeader{Name: "payload.bin", Method: zip.Store})
	if err != nil {
		return nil, err
	}
	block := bytes.Repeat([]byte("FERRY-REAL-JVM-DEP-PAYLOAD-0123456789ABCDEF\n"), 1600)
	if _, err := pw.Write(block); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: mkrealjar <out.jar> <version>")
		os.Exit(2)
	}
	outJar, ver := os.Args[1], os.Args[2]
	tmp, err := os.MkdirTemp("", "mkrealjar-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmp)

	srcFile := filepath.Join(tmp, "Main.java")
	if err := os.WriteFile(srcFile, []byte(javaSrc), 0o644); err != nil {
		panic(err)
	}
	cmd := exec.Command("javac", "--release", "17", "-d", tmp, srcFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "javac failed: %v\n%s\n", err, string(out))
		os.Exit(1)
	}

	depBytes, err := buildInnerDepJar()
	if err != nil {
		panic(err)
	}

	if err := os.MkdirAll(filepath.Dir(outJar), 0o755); err != nil {
		panic(err)
	}
	f, err := os.Create(outJar)
	if err != nil {
		panic(err)
	}
	zw := zip.NewWriter(f)

	addText := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			panic(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			panic(err)
		}
	}
	addText("META-INF/MANIFEST.MF", "Manifest-Version: 1.0\nMain-Class: Main\n\n")
	addText("ver.txt", ver+"\n")

	ents, err := os.ReadDir(tmp)
	if err != nil {
		panic(err)
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".class") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(tmp, e.Name()))
		if err != nil {
			panic(err)
		}
		w, err := zw.Create(e.Name())
		if err != nil {
			panic(err)
		}
		if _, err := w.Write(b); err != nil {
			panic(err)
		}
	}

	hdr := &zip.FileHeader{
		Name:               "BOOT-INF/lib/dep.jar",
		Method:             zip.Store,
		CRC32:              crc32.ChecksumIEEE(depBytes),
		UncompressedSize64: uint64(len(depBytes)),
		CompressedSize64:   uint64(len(depBytes)),
	}
	lw, err := zw.CreateRaw(hdr)
	if err != nil {
		panic(err)
	}
	if _, err := lw.Write(depBytes); err != nil {
		panic(err)
	}

	if err := zw.Close(); err != nil {
		panic(err)
	}
	if err := f.Close(); err != nil {
		panic(err)
	}
}
