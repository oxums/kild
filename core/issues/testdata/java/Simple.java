import java.util.List;

public class Simple {
    static int total(List<Integer> prices) {
        return prices.stream().mapToInt(p -> 10 / p).sum();
    }

    public static void main(String[] args) {
        System.out.println(total(List.of(1, 0)));
    }
}
