import socket
import threading


def test_opens_socket():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.bind(("127.0.0.1", 0))
    srv.listen(1)
    port = srv.getsockname()[1]

    def accept_one():
        conn, _ = srv.accept()
        conn.sendall(b"pong")
        conn.close()

    t = threading.Thread(target=accept_one, daemon=True)
    t.start()
    cli = socket.create_connection(("127.0.0.1", port), timeout=2.0)
    data = cli.recv(16)
    cli.close()
    t.join(timeout=2.0)
    srv.close()
    assert data == b"pong"
