import sys

from book import Book, commands


def main(args):
    if len(args) < 2 or args[1] not in commands:
        print("usage")
        return 2
    try:
        code, output = commands[args[1]](Book(args[0]), args[2:])
    except (OSError, ValueError) as error:
        print(error, file=sys.stderr)
        return 2
    print(output)
    return code


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
